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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Pure-Go X11 wire protocol client supporting:
//  - MIT-SHM 1.2 (AttachFd + GetImage over memfd_create / SCM_RIGHTS) for
//    zero-subprocess X11 desktop capture
//  - XInputExtension 2.1 (XIQueryVersion + XISelectEvents for RawMotion,
//    RawButtonPress, RawKeyPress) for zero-polling physical-takeover detection.
//
// All methods degrade gracefully (returning error) when DISPLAY is unavailable
// or the X server does not advertise MIT-SHM 1.2 / XI 2.1 so Host falls back
// cleanly to scrot/import/xdotool.

const (
	x11OpcodeQueryExtension = 98
	x11EventGeneric         = 35

	// MIT-SHM 1.2 minor opcodes.
	shmMinorQueryVersion = 0
	shmMinorDetach       = 2
	shmMinorGetImage     = 4
	shmMinorAttachFd     = 6

	// XInputExtension 2.1 minor opcodes & raw event types.
	xiMinorSelectEvents = 46
	xiMinorQueryVersion = 47
	xiRawKeyPress       = 13
	xiRawButtonPress    = 15
	xiRawMotion         = 17
	xiAllMasterDevices  = 1
)

type x11NativeConn struct {
	conn           *net.UnixConn
	rootWindow     uint32
	rootWidth      uint16
	rootHeight     uint16
	rootDepth      byte
	maxReqWords    uint16
	argb32VisualID uint32
	resIDBase      uint32
	resIDMask      uint32
	nextResID      uint32
	seq            uint16
}

func parseX11DisplayNum(display string) (int, error) {
	d := strings.TrimSpace(display)
	if d == "" {
		return 0, errors.New("DISPLAY is empty")
	}
	colon := strings.LastIndexByte(d, ':')
	if colon < 0 {
		return 0, fmt.Errorf("invalid DISPLAY %q", d)
	}
	numPart := d[colon+1:]
	if dot := strings.IndexByte(numPart, '.'); dot >= 0 {
		numPart = numPart[:dot]
	}
	n, err := strconv.Atoi(numPart)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid DISPLAY number in %q", d)
	}
	return n, nil
}

func readXAuthorityCookie(displayNum int) (string, []byte) {
	authPath := strings.TrimSpace(os.Getenv("XAUTHORITY"))
	if authPath == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			authPath = filepath.Join(home, ".Xauthority")
		}
	}
	if authPath == "" {
		return "", nil
	}
	raw, err := os.ReadFile(authPath)
	if err != nil || len(raw) == 0 {
		return "", nil
	}
	dispStr := strconv.Itoa(displayNum)
	off := 0
	readStr := func() (string, bool) {
		if off+2 > len(raw) {
			return "", false
		}
		n := int(binary.BigEndian.Uint16(raw[off : off+2]))
		off += 2
		if off+n > len(raw) {
			return "", false
		}
		s := string(raw[off : off+n])
		off += n
		return s, true
	}
	for off+2 <= len(raw) {
		off += 2 // family
		if _, ok := readStr(); !ok {
			break
		}
		num, ok := readStr()
		if !ok {
			break
		}
		name, ok := readStr()
		if !ok {
			break
		}
		data, ok := readStr()
		if !ok {
			break
		}
		if (num == "" || num == dispStr) && name == "MIT-MAGIC-COOKIE-1" {
			return name, []byte(data)
		}
	}
	return "", nil
}

func pad4(n int) int {
	return (4 - (n % 4)) % 4
}

func dialX11Native(display string, timeout time.Duration) (*x11NativeConn, error) {
	dispNum, err := parseX11DisplayNum(display)
	if err != nil {
		return nil, err
	}
	sockPath := fmt.Sprintf("/tmp/.X11-unix/X%d", dispNum)
	d := net.Dialer{Timeout: timeout}
	rawConn, err := d.Dial("unix", sockPath)
	if err != nil {
		return nil, err
	}
	uconn, ok := rawConn.(*net.UnixConn)
	if !ok {
		_ = rawConn.Close()
		return nil, errors.New("X11 socket is not a UnixConn")
	}
	if timeout > 0 {
		_ = uconn.SetDeadline(time.Now().Add(timeout))
	}

	authName, authData := readXAuthorityCookie(dispNum)
	var setup bytes.Buffer
	setup.WriteByte('l') // LSB-first (little-endian)
	setup.WriteByte(0)
	_ = binary.Write(&setup, binary.LittleEndian, uint16(11))
	_ = binary.Write(&setup, binary.LittleEndian, uint16(0))
	_ = binary.Write(&setup, binary.LittleEndian, uint16(len(authName)))
	_ = binary.Write(&setup, binary.LittleEndian, uint16(len(authData)))
	_ = binary.Write(&setup, binary.LittleEndian, uint16(0))
	setup.WriteString(authName)
	setup.Write(make([]byte, pad4(len(authName))))
	setup.Write(authData)
	setup.Write(make([]byte, pad4(len(authData))))

	if _, err := uconn.Write(setup.Bytes()); err != nil {
		_ = uconn.Close()
		return nil, err
	}

	hdr := make([]byte, 8)
	if _, err := io.ReadFull(uconn, hdr); err != nil {
		_ = uconn.Close()
		return nil, err
	}
	extraLen := int(binary.LittleEndian.Uint16(hdr[6:8])) * 4
	body := make([]byte, extraLen)
	if _, err := io.ReadFull(uconn, body); err != nil {
		_ = uconn.Close()
		return nil, err
	}
	if hdr[0] != 1 {
		_ = uconn.Close()
		return nil, fmt.Errorf("X11 handshake rejected (status=%d)", hdr[0])
	}
	if len(body) < 32 {
		_ = uconn.Close()
		return nil, errors.New("X11 setup reply truncated")
	}

	resBase := binary.LittleEndian.Uint32(body[4:8])
	resMask := binary.LittleEndian.Uint32(body[8:12])
	maxReqWords := binary.LittleEndian.Uint16(body[18:20])
	vendorLen := int(binary.LittleEndian.Uint16(body[16:18]))
	numFormats := int(body[21])
	screenOff := 32 + vendorLen + pad4(vendorLen) + numFormats*8
	if screenOff+40 > len(body) {
		_ = uconn.Close()
		return nil, errors.New("X11 root screen descriptor missing")
	}
	rootWin := binary.LittleEndian.Uint32(body[screenOff : screenOff+4])
	rootW := binary.LittleEndian.Uint16(body[screenOff+20 : screenOff+22])
	rootH := binary.LittleEndian.Uint16(body[screenOff+22 : screenOff+24])
	rootDepth := body[screenOff+38]
	allowedDepths := int(body[screenOff+39])

	// Scan allowed DEPTH descriptors on screen 0 for a 32-bit TrueColor ARGB visual.
	var argb32Visual uint32
	dOff := screenOff + 40
	for d := 0; d < allowedDepths && dOff+8 <= len(body); d++ {
		depth := body[dOff]
		numVisuals := int(binary.LittleEndian.Uint16(body[dOff+2 : dOff+4]))
		dOff += 8
		for v := 0; v < numVisuals && dOff+24 <= len(body); v++ {
			if depth == 32 && argb32Visual == 0 && body[dOff+4] == 4 /* TrueColor */ {
				argb32Visual = binary.LittleEndian.Uint32(body[dOff : dOff+4])
			}
			dOff += 24
		}
	}

	return &x11NativeConn{
		conn:           uconn,
		rootWindow:     rootWin,
		rootWidth:      rootW,
		rootHeight:     rootH,
		rootDepth:      rootDepth,
		maxReqWords:    maxReqWords,
		argb32VisualID: argb32Visual,
		resIDBase:      resBase,
		resIDMask:      resMask,
	}, nil
}

func (x *x11NativeConn) Close() {
	if x != nil && x.conn != nil {
		_ = x.conn.Close()
	}
}

func (x *x11NativeConn) allocID() uint32 {
	x.nextResID++
	return x.resIDBase | (x.nextResID & x.resIDMask)
}

func (x *x11NativeConn) readReplyForSeq(wantSeq uint16) ([]byte, error) {
	for {
		hdr := make([]byte, 32)
		if _, err := io.ReadFull(x.conn, hdr); err != nil {
			return nil, err
		}
		switch hdr[0] {
		case 0: // X11 Error
			return nil, fmt.Errorf(
				"X11 error code=%d major=%d minor=%d",
				hdr[1],
				hdr[10],
				binary.LittleEndian.Uint16(hdr[8:10]),
			)
		case 1: // X11 Reply
			extraWords := binary.LittleEndian.Uint32(hdr[4:8])
			var extra []byte
			if extraWords > 0 {
				if extraWords > 1<<20 {
					return nil, errors.New("X11 reply exceeds safety bound")
				}
				extra = make([]byte, extraWords*4)
				if _, err := io.ReadFull(x.conn, extra); err != nil {
					return nil, err
				}
			}
			if binary.LittleEndian.Uint16(hdr[2:4]) == wantSeq {
				return append(hdr, extra...), nil
			}
		default:
			// Discard interleaved event (handle GenericEvent extra length).
			if hdr[0]&0x7f == x11EventGeneric {
				extraWords := binary.LittleEndian.Uint32(hdr[4:8])
				if extraWords > 0 && extraWords < 1<<16 {
					_, _ = io.CopyN(io.Discard, x.conn, int64(extraWords*4))
				}
			}
		}
	}
}

func (x *x11NativeConn) queryExtension(name string) (majorOpcode byte, present bool, err error) {
	pad := pad4(len(name))
	reqLenWords := uint16((8 + len(name) + pad) / 4)
	req := make([]byte, int(reqLenWords)*4)
	req[0] = x11OpcodeQueryExtension
	binary.LittleEndian.PutUint16(req[2:4], reqLenWords)
	binary.LittleEndian.PutUint16(req[4:6], uint16(len(name)))
	copy(req[8:], name)

	x.seq++
	if _, err := x.conn.Write(req); err != nil {
		return 0, false, err
	}
	reply, err := x.readReplyForSeq(x.seq)
	if err != nil {
		return 0, false, err
	}
	return reply[9], reply[8] != 0, nil
}

func (x *x11NativeConn) queryMITSHMVersion(shmOpcode byte) (major, minor uint16, err error) {
	req := make([]byte, 4)
	req[0] = shmOpcode
	req[1] = shmMinorQueryVersion
	binary.LittleEndian.PutUint16(req[2:4], 1)
	x.seq++
	if _, err := x.conn.Write(req); err != nil {
		return 0, 0, err
	}
	reply, err := x.readReplyForSeq(x.seq)
	if err != nil {
		return 0, 0, err
	}
	return binary.LittleEndian.Uint16(reply[8:10]), binary.LittleEndian.Uint16(reply[10:12]), nil
}

func createMemfdAnon(name string, size int64) (int, error) {
	// Create a private unlinked backing file in /dev/shm (or os.TempDir()) so
	// AttachFd works identically across amd64/arm64/riscv64 without arch-specific
	// syscall numbers while remaining pure-Go CGO_ENABLED=0!
	dir := "/dev/shm"
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		dir = os.TempDir()
	}
	f, err := os.CreateTemp(dir, "adk-computer-use-shm-"+name+"-*")
	if err != nil {
		return -1, err
	}
	_ = os.Remove(f.Name())
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return -1, err
	}
	fd, dupErr := syscall.Dup(int(f.Fd()))
	_ = f.Close()
	if dupErr != nil {
		return -1, dupErr
	}
	syscall.CloseOnExec(fd)
	return fd, nil
}

// captureX11MITSHM captures the X11 root window using pure-Go MIT-SHM 1.2
// (AttachFd + GetImage over Unix SCM_RIGHTS) without spawning scrot/import.
func captureX11MITSHM(ctx context.Context) (*image.RGBA, error) {
	display := strings.TrimSpace(os.Getenv("DISPLAY"))
	if display == "" {
		return nil, errors.New("DISPLAY not set")
	}
	timeout := 2 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	x, err := dialX11Native(display, timeout)
	if err != nil {
		return nil, err
	}
	defer x.Close()

	shmOp, present, err := x.queryExtension("MIT-SHM")
	if err != nil || !present {
		return nil, errors.New("MIT-SHM extension unavailable")
	}
	maj, min, err := x.queryMITSHMVersion(shmOp)
	if err != nil || maj < 1 || (maj == 1 && min < 2) {
		return nil, fmt.Errorf("MIT-SHM 1.2+ required (got %d.%d)", maj, min)
	}

	w, h := int(x.rootWidth), int(x.rootHeight)
	if w <= 0 || h <= 0 || w > 16384 || h > 16384 {
		return nil, fmt.Errorf("invalid X11 root geometry %dx%d", w, h)
	}
	if x.rootDepth != 24 && x.rootDepth != 32 {
		return nil, fmt.Errorf("unsupported X11 root depth %d (want 24 or 32)", x.rootDepth)
	}
	bufLen := w * h * 4
	fd, err := createMemfdAnon("x11", int64(bufLen))
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.Close(fd) }()

	mapped, err := syscall.Mmap(fd, 0, bufLen, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.Munmap(mapped) }()

	shmSeg := x.allocID()
	attachReq := make([]byte, 12)
	attachReq[0] = shmOp
	attachReq[1] = shmMinorAttachFd
	binary.LittleEndian.PutUint16(attachReq[2:4], 3)
	binary.LittleEndian.PutUint32(attachReq[4:8], shmSeg)
	attachReq[8] = 0 // read_only = false (server writes pixels into segment)

	x.seq++
	rights := syscall.UnixRights(fd)
	if _, _, err := x.conn.WriteMsgUnix(attachReq, rights, nil); err != nil {
		return nil, fmt.Errorf("MIT-SHM AttachFd send: %w", err)
	}
	defer func() {
		detachReq := make([]byte, 8)
		detachReq[0] = shmOp
		detachReq[1] = shmMinorDetach
		binary.LittleEndian.PutUint16(detachReq[2:4], 2)
		binary.LittleEndian.PutUint32(detachReq[4:8], shmSeg)
		_, _ = x.conn.Write(detachReq)
	}()

	// MIT-SHM GetImage (minor opcode 4, 32 bytes / 8 words).
	getImg := make([]byte, 32)
	getImg[0] = shmOp
	getImg[1] = shmMinorGetImage
	binary.LittleEndian.PutUint16(getImg[2:4], 8)
	binary.LittleEndian.PutUint32(getImg[4:8], x.rootWindow)
	binary.LittleEndian.PutUint16(getImg[8:10], 0)  // x
	binary.LittleEndian.PutUint16(getImg[10:12], 0) // y
	binary.LittleEndian.PutUint16(getImg[12:14], uint16(w))
	binary.LittleEndian.PutUint16(getImg[14:16], uint16(h))
	binary.LittleEndian.PutUint32(getImg[16:20], 0xFFFFFFFF) // plane-mask
	getImg[20] = 2                                           // ZPixmap
	binary.LittleEndian.PutUint32(getImg[24:28], shmSeg)
	binary.LittleEndian.PutUint32(getImg[28:32], 0) // offset

	x.seq++
	if _, err := x.conn.Write(getImg); err != nil {
		return nil, fmt.Errorf("MIT-SHM GetImage send: %w", err)
	}
	if _, err := x.readReplyForSeq(x.seq); err != nil {
		return nil, fmt.Errorf("MIT-SHM GetImage reply: %w", err)
	}

	// Copy BGRA/BGRX pixels out of shared memory into image.RGBA directly so
	// caller encodes JPEG once via hostcore.NormalizeImage.
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < bufLen; i += 4 {
		img.Pix[i+0] = mapped[i+2]
		img.Pix[i+1] = mapped[i+1]
		img.Pix[i+2] = mapped[i+0]
		img.Pix[i+3] = 0xFF
	}
	_ = unsafe.Sizeof(bufLen) // keep syscall/mmap alignment self-contained
	return img, nil
}

// startX11XI2TakeoverMonitor subscribes to XInputExtension 2.1 raw pointer and
// keyboard events (XI_RawMotion, XI_RawButtonPress, XI_RawKeyPress) on the root
// window for immediate physical-takeover detection without polling subprocesses.
func startX11XI2TakeoverMonitor(ctx context.Context, onTakeover func(reason string)) (func(), error) {
	display := strings.TrimSpace(os.Getenv("DISPLAY"))
	if display == "" || onTakeover == nil {
		return nil, errors.New("X11 DISPLAY unavailable")
	}
	x, err := dialX11Native(display, 2*time.Second)
	if err != nil {
		return nil, err
	}
	xiOp, present, err := x.queryExtension("XInputExtension")
	if err != nil || !present {
		x.Close()
		return nil, errors.New("XInputExtension unavailable")
	}

	// XIQueryVersion(2, 1)
	qv := make([]byte, 8)
	qv[0] = xiOp
	qv[1] = xiMinorQueryVersion
	binary.LittleEndian.PutUint16(qv[2:4], 2)
	binary.LittleEndian.PutUint16(qv[4:6], 2)
	binary.LittleEndian.PutUint16(qv[6:8], 1)
	x.seq++
	if _, err := x.conn.Write(qv); err != nil {
		x.Close()
		return nil, err
	}
	reply, err := x.readReplyForSeq(x.seq)
	if err != nil {
		x.Close()
		return nil, err
	}
	if binary.LittleEndian.Uint16(reply[8:10]) < 2 {
		x.Close()
		return nil, errors.New("XInputExtension < 2.0")
	}

	// XISelectEvents on root window for XIAllMasterDevices: RawKeyPress | RawButtonPress | RawMotion.
	mask := uint32((1 << xiRawKeyPress) | (1 << xiRawButtonPress) | (1 << xiRawMotion))
	sel := make([]byte, 20)
	sel[0] = xiOp
	sel[1] = xiMinorSelectEvents
	binary.LittleEndian.PutUint16(sel[2:4], 5)
	binary.LittleEndian.PutUint32(sel[4:8], x.rootWindow)
	binary.LittleEndian.PutUint16(sel[8:10], 1) // num_mask = 1
	binary.LittleEndian.PutUint16(sel[12:14], xiAllMasterDevices)
	binary.LittleEndian.PutUint16(sel[14:16], 1) // mask_len = 1 (4 bytes)
	binary.LittleEndian.PutUint32(sel[16:20], mask)
	x.seq++
	if _, err := x.conn.Write(sel); err != nil {
		x.Close()
		return nil, err
	}
	// Clear handshake deadline for continuous event streaming.
	_ = x.conn.SetDeadline(time.Time{})

	stopCh := make(chan struct{})
	go func() {
		defer x.Close()
		hdr := make([]byte, 32)
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			default:
			}
			if _, err := io.ReadFull(x.conn, hdr); err != nil {
				return
			}
			if hdr[0]&0x7f == x11EventGeneric {
				extraWords := binary.LittleEndian.Uint32(hdr[4:8])
				if extraWords >= 1<<16 {
					return
				}
				if extraWords > 0 {
					if _, err := io.CopyN(io.Discard, x.conn, int64(extraWords)*4); err != nil {
						return
					}
				}
				if hdr[1] == xiOp {
					evType := binary.LittleEndian.Uint16(hdr[8:10])
					switch evType {
					case xiRawMotion:
						// Wake tolerance-gated pointer polling instead of yielding on 1-count jitter.
						onTakeover(xi2ReasonRawMotion)
					case xiRawButtonPress:
						onTakeover(xi2ReasonRawButton)
					case xiRawKeyPress:
						onTakeover(xi2ReasonRawKey)
					}
				}
			}
		}
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(stopCh)
			x.Close()
		})
	}
	go func() {
		<-ctx.Done()
		stop()
	}()
	return stop, nil
}
