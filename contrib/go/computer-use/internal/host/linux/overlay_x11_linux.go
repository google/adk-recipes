// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux

package linux

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/overlayrender"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

const (
	x11OpCreateWindow      = 1
	x11OpDestroyWindow     = 4
	x11OpMapWindow         = 8
	x11OpInternAtom        = 16
	x11OpGetSelectionOwner = 23
	x11OpCreateGC          = 55
	x11OpFreeGC            = 60
	x11OpPutImage          = 72
	x11OpCreateCmap        = 78
	x11OpFreeCmap          = 79

	// X11 CreateWindow value masks (ascending bit order).
	x11CWBackPixel        = 1 << 1
	x11CWBorderPixel      = 1 << 3
	x11CWOverrideRedirect = 1 << 9
	x11CWColormap         = 1 << 13

	// X11 SHAPE extension minor opcode + constants.
	x11ShapeMinorRectangles = 1
	x11ShapeSet             = 0
	x11ShapeInput           = 2

	x11ImageFormatZPixmap = 2
)

// x11OverlayCapabilities summarizes X11 composited overlay support probed over the wire.
type x11OverlayCapabilities struct {
	Width              int
	Height             int
	ARGB32VisualID     uint32
	HasComposite       bool
	HasCompositorOwner bool
	HasShape           bool
	ShapeOpcode        byte
}

// x11NativeOverlay renders protocol.OverlaySnapshot frames onto a best-effort,
// click-through, override-redirect 32-bit ARGB X11 window over a pure-Go Unix
// socket (zero CGo, zero X11 C headers). Strictly opt-in via
// ADK_COMPUTER_USE_NATIVE_OVERLAY=1 so headless/Docker/OSWorld runs stay 100% untouched.
type x11NativeOverlay struct {
	conn   *x11NativeConn
	winID  uint32
	gcID   uint32
	cmapID uint32
	width  int
	height int

	mu         sync.Mutex
	latest     protocol.OverlaySnapshot
	hasPending bool
	closed     bool
	notifyCh   chan struct{}
	stopCh     chan struct{}
	doneCh     chan struct{}
	closeOnce  sync.Once
}

func startNativeX11Overlay() (linuxOverlaySink, error) {
	if strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != "" {
		return nil, errors.New("wayland session detected (WAYLAND_DISPLAY set); skipping X11 override-redirect overlay")
	}
	display := strings.TrimSpace(os.Getenv("DISPLAY"))
	if display == "" {
		return nil, errors.New("DISPLAY is empty")
	}
	conn, err := dialX11Native(display, 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("dial X11: %w", err)
	}

	caps, err := probeX11OverlayCapabilities(conn)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if caps.ARGB32VisualID == 0 {
		conn.Close()
		return nil, fmt.Errorf(
			"no 32-bit ARGB TrueColor visual (composite=%v shape=%v)",
			caps.HasComposite,
			caps.HasShape,
		)
	}
	if !caps.HasComposite || !caps.HasCompositorOwner {
		conn.Close()
		return nil, fmt.Errorf(
			"no active X11 compositor (_NET_WM_CM_S0 owned=%v composite=%v); refusing uncomposited overlay",
			caps.HasCompositorOwner,
			caps.HasComposite,
		)
	}
	if !caps.HasShape {
		conn.Close()
		return nil, errors.New("X11 SHAPE extension unavailable for click-through input")
	}
	if caps.Width <= 0 || caps.Height <= 0 {
		conn.Close()
		return nil, errors.New("invalid X11 root dimensions")
	}

	ov, err := createX11OverlayWindow(conn, caps)
	if err != nil {
		conn.Close()
		return nil, err
	}
	// Clear the 2s setup deadline only after capability probing and window creation complete.
	_ = conn.conn.SetDeadline(time.Time{})
	log.Printf("adk-computer-use linux native x11 overlay active (%dx%d visual=0x%x composite=%v)",
		ov.width, ov.height, caps.ARGB32VisualID, caps.HasComposite)
	go ov.renderLoop()
	return ov, nil
}

func probeX11CompositorOwner(conn *x11NativeConn) bool {
	const atomName = "_NET_WM_CM_S0"
	pad := (4 - (len(atomName) % 4)) % 4
	reqLen := 8 + len(atomName) + pad
	req := make([]byte, reqLen)
	req[0] = x11OpInternAtom
	req[1] = 1 // only-if-exists = true
	binary.LittleEndian.PutUint16(req[2:4], uint16(reqLen/4))
	binary.LittleEndian.PutUint16(req[4:6], uint16(len(atomName)))
	copy(req[8:], atomName)
	if _, err := conn.conn.Write(req); err != nil {
		return false
	}
	conn.seq++
	reply, err := conn.readReplyForSeq(conn.seq)
	if err != nil || len(reply) < 12 {
		return false
	}
	atom := binary.LittleEndian.Uint32(reply[8:12])
	if atom == 0 {
		return false
	}

	ownerReq := make([]byte, 8)
	ownerReq[0] = x11OpGetSelectionOwner
	binary.LittleEndian.PutUint16(ownerReq[2:4], 2)
	binary.LittleEndian.PutUint32(ownerReq[4:8], atom)
	if _, err := conn.conn.Write(ownerReq); err != nil {
		return false
	}
	conn.seq++
	ownerReply, err := conn.readReplyForSeq(conn.seq)
	if err != nil || len(ownerReply) < 12 {
		return false
	}
	return binary.LittleEndian.Uint32(ownerReply[8:12]) != 0
}

func probeX11OverlayCapabilities(conn *x11NativeConn) (x11OverlayCapabilities, error) {
	caps := x11OverlayCapabilities{
		Width:          int(conn.rootWidth),
		Height:         int(conn.rootHeight),
		ARGB32VisualID: conn.argb32VisualID,
	}
	if _, ok, err := conn.queryExtension("Composite"); err == nil {
		caps.HasComposite = ok
	}
	if caps.HasComposite {
		caps.HasCompositorOwner = probeX11CompositorOwner(conn)
	}
	shapeOp, shapeOK, err := conn.queryExtension("SHAPE")
	if err != nil {
		return caps, fmt.Errorf("query SHAPE extension: %w", err)
	}
	caps.HasShape = shapeOK
	caps.ShapeOpcode = shapeOp
	return caps, nil
}

func createX11OverlayWindow(conn *x11NativeConn, caps x11OverlayCapabilities) (*x11NativeOverlay, error) {
	cmapID := conn.allocID()
	winID := conn.allocID()
	gcID := conn.allocID()

	// 1. CreateColormap (alloc=None, mid=cmapID, window=root, visual=ARGB32).
	cmapReq := make([]byte, 16)
	cmapReq[0] = x11OpCreateCmap
	cmapReq[1] = 0 // AllocNone
	binary.LittleEndian.PutUint16(cmapReq[2:4], 4)
	binary.LittleEndian.PutUint32(cmapReq[4:8], cmapID)
	binary.LittleEndian.PutUint32(cmapReq[8:12], conn.rootWindow)
	binary.LittleEndian.PutUint32(cmapReq[12:16], caps.ARGB32VisualID)
	if _, err := conn.conn.Write(cmapReq); err != nil {
		return nil, fmt.Errorf("CreateColormap: %w", err)
	}
	conn.seq++

	// 2. CreateWindow (depth=32, InputOutput, override_redirect=1, transparent pixel=0).
	const mask = uint32(x11CWBackPixel | x11CWBorderPixel | x11CWOverrideRedirect | x11CWColormap)
	winReq := make([]byte, 32+4*4)
	winReq[0] = x11OpCreateWindow
	winReq[1] = 32 // 32-bit ARGB depth
	binary.LittleEndian.PutUint16(winReq[2:4], uint16(len(winReq)/4))
	binary.LittleEndian.PutUint32(winReq[4:8], winID)
	binary.LittleEndian.PutUint32(winReq[8:12], conn.rootWindow)
	binary.LittleEndian.PutUint16(winReq[12:14], 0) // x
	binary.LittleEndian.PutUint16(winReq[14:16], 0) // y
	binary.LittleEndian.PutUint16(winReq[16:18], uint16(caps.Width))
	binary.LittleEndian.PutUint16(winReq[18:20], uint16(caps.Height))
	binary.LittleEndian.PutUint16(winReq[20:22], 0) // border width
	binary.LittleEndian.PutUint16(winReq[22:24], 1) // InputOutput
	binary.LittleEndian.PutUint32(winReq[24:28], caps.ARGB32VisualID)
	binary.LittleEndian.PutUint32(winReq[28:32], mask)
	// Values in ascending mask bit order: BackPixel, BorderPixel, OverrideRedirect, Colormap.
	binary.LittleEndian.PutUint32(winReq[32:36], 0)
	binary.LittleEndian.PutUint32(winReq[36:40], 0)
	binary.LittleEndian.PutUint32(winReq[40:44], 1)
	binary.LittleEndian.PutUint32(winReq[44:48], cmapID)
	if _, err := conn.conn.Write(winReq); err != nil {
		return nil, fmt.Errorf("CreateWindow: %w", err)
	}
	conn.seq++

	// 3. SHAPE ShapeRectangles(ShapeSet, ShapeInput, 0 rects) -> full click-through!
	shapeReq := make([]byte, 16)
	shapeReq[0] = caps.ShapeOpcode
	shapeReq[1] = x11ShapeMinorRectangles
	binary.LittleEndian.PutUint16(shapeReq[2:4], 4)
	shapeReq[4] = x11ShapeSet
	shapeReq[5] = x11ShapeInput
	shapeReq[6] = 0 // Unsorted
	binary.LittleEndian.PutUint32(shapeReq[8:12], winID)
	if _, err := conn.conn.Write(shapeReq); err != nil {
		return nil, fmt.Errorf("ShapeRectangles: %w", err)
	}
	conn.seq++

	// 4. CreateGC on the 32-bit overlay window.
	gcReq := make([]byte, 16)
	gcReq[0] = x11OpCreateGC
	binary.LittleEndian.PutUint16(gcReq[2:4], 4)
	binary.LittleEndian.PutUint32(gcReq[4:8], gcID)
	binary.LittleEndian.PutUint32(gcReq[8:12], winID)
	binary.LittleEndian.PutUint32(gcReq[12:16], 0) // value-mask=0
	if _, err := conn.conn.Write(gcReq); err != nil {
		return nil, fmt.Errorf("CreateGC: %w", err)
	}
	conn.seq++

	// 5. MapWindow.
	mapReq := make([]byte, 8)
	mapReq[0] = x11OpMapWindow
	binary.LittleEndian.PutUint16(mapReq[2:4], 2)
	binary.LittleEndian.PutUint32(mapReq[4:8], winID)
	if _, err := conn.conn.Write(mapReq); err != nil {
		return nil, fmt.Errorf("MapWindow: %w", err)
	}
	conn.seq++

	return &x11NativeOverlay{
		conn:     conn,
		winID:    winID,
		gcID:     gcID,
		cmapID:   cmapID,
		width:    caps.Width,
		height:   caps.Height,
		notifyCh: make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}, nil
}

func (o *x11NativeOverlay) renderLoop() {
	defer close(o.doneCh)
	defer o.cleanupX11()

	// Push initial transparent frame.
	_ = o.pushSnapshot(protocol.OverlaySnapshot{})

	for {
		select {
		case <-o.stopCh:
			return
		case <-o.notifyCh:
			o.mu.Lock()
			if o.closed {
				o.mu.Unlock()
				return
			}
			snap := o.latest
			o.hasPending = false
			o.mu.Unlock()

			if err := o.pushSnapshot(snap); err != nil {
				log.Printf("adk-computer-use linux native x11 overlay stopped: %v", err)
				return
			}
		}
	}
}

func (o *x11NativeOverlay) pushSnapshot(snap protocol.OverlaySnapshot) error {
	frame := overlayrender.Render(snap, o.width, o.height, overlayrender.PixelFormatBGRA)
	if len(frame.Pix) < o.width*o.height*4 {
		return nil
	}
	// Chunk PutImage into horizontal strips that strictly respect X11 max request length.
	maxReqBytes := int(o.conn.maxReqWords) * 4
	if maxReqBytes < 4096 {
		maxReqBytes = 65536
	}
	if maxReqBytes > 256*1024 {
		maxReqBytes = 256 * 1024
	}
	rowBytes := o.width * 4
	rowsPerStrip := (maxReqBytes - 24) / rowBytes
	if rowsPerStrip < 1 {
		rowsPerStrip = 1
	}

	hdr := make([]byte, 24)
	for y := 0; y < o.height; y += rowsPerStrip {
		stripH := rowsPerStrip
		if y+stripH > o.height {
			stripH = o.height - y
		}
		dataLen := stripH * rowBytes
		reqLenWords := uint16((24 + dataLen) / 4)
		hdr[0] = x11OpPutImage
		hdr[1] = x11ImageFormatZPixmap
		binary.LittleEndian.PutUint16(hdr[2:4], reqLenWords)
		binary.LittleEndian.PutUint32(hdr[4:8], o.winID)
		binary.LittleEndian.PutUint32(hdr[8:12], o.gcID)
		binary.LittleEndian.PutUint16(hdr[12:14], uint16(o.width))
		binary.LittleEndian.PutUint16(hdr[14:16], uint16(stripH))
		binary.LittleEndian.PutUint16(hdr[16:18], 0)
		binary.LittleEndian.PutUint16(hdr[18:20], uint16(y))
		hdr[20] = 0  // left-pad
		hdr[21] = 32 // depth
		hdr[22] = 0
		hdr[23] = 0

		if _, err := o.conn.conn.Write(hdr); err != nil {
			return err
		}
		start := y * rowBytes
		if _, err := o.conn.conn.Write(frame.Pix[start : start+dataLen]); err != nil {
			return err
		}
		o.conn.seq++
	}
	return nil
}

func (o *x11NativeOverlay) cleanupX11() {
	if o.conn == nil || o.conn.conn == nil {
		return
	}
	sendDestroy := func(op byte, id uint32) {
		if id == 0 {
			return
		}
		req := make([]byte, 8)
		req[0] = op
		binary.LittleEndian.PutUint16(req[2:4], 2)
		binary.LittleEndian.PutUint32(req[4:8], id)
		_, _ = o.conn.conn.Write(req)
	}
	sendDestroy(x11OpFreeGC, o.gcID)
	sendDestroy(x11OpDestroyWindow, o.winID)
	sendDestroy(x11OpFreeCmap, o.cmapID)
	o.conn.Close()
}

func (o *x11NativeOverlay) Update(snap protocol.OverlaySnapshot) {
	if o == nil {
		return
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.latest = snap
	o.hasPending = true
	select {
	case o.notifyCh <- struct{}{}:
	default:
	}
	o.mu.Unlock()
}

func (o *x11NativeOverlay) Close() error {
	if o == nil {
		return nil
	}
	o.closeOnce.Do(func() {
		o.mu.Lock()
		o.closed = true
		close(o.stopCh)
		o.mu.Unlock()
		select {
		case <-o.doneCh:
		case <-time.After(1 * time.Second):
			if o.conn != nil {
				o.conn.Close()
			}
		}
	})
	return nil
}
