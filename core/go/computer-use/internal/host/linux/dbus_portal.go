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

package linux

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	dbusMsgTypeMethodCall   = 1
	dbusMsgTypeMethodReturn = 2
	dbusMsgTypeError        = 3
	dbusMsgTypeSignal       = 4

	dbusFieldPath        = 1
	dbusFieldInterface   = 2
	dbusFieldMember      = 3
	dbusFieldErrorName   = 4
	dbusFieldReplySerial = 5
	dbusFieldDestination = 6
	dbusFieldSender      = 7
	dbusFieldSignature   = 8

	dbusMaxHeaderBytes = 1 << 20
	dbusMaxBodyBytes   = 16 << 20
	dbusDefaultTimeout = 5 * time.Second
)

// resolveDBusSessionUnixAddr resolves a D-Bus session bus address (or
// DBUS_SESSION_BUS_ADDRESS / XDG_RUNTIME_DIR fallback) to a Unix socket address
// suitable for net.Dial("unix", ...).
func resolveDBusSessionUnixAddr(rawAddr string, getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	addr := strings.TrimSpace(rawAddr)
	if addr == "" {
		addr = strings.TrimSpace(getenv("DBUS_SESSION_BUS_ADDRESS"))
	}
	if addr == "" {
		if runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
			return filepath.Join(runtimeDir, "bus"), nil
		}
		return "", errors.New("DBUS_SESSION_BUS_ADDRESS is unset and XDG_RUNTIME_DIR is empty")
	}

	for _, entry := range strings.Split(addr, ";") {
		entry = strings.TrimSpace(entry)
		if !strings.HasPrefix(entry, "unix:") {
			continue
		}
		params := strings.TrimPrefix(entry, "unix:")
		for _, kv := range strings.Split(params, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			unescaped, err := url.PathUnescape(v)
			if err != nil {
				unescaped = v
			}
			switch k {
			case "path":
				if unescaped != "" {
					return unescaped, nil
				}
			case "abstract":
				if unescaped != "" {
					return "@" + unescaped, nil
				}
			case "runtime":
				if strings.EqualFold(unescaped, "yes") {
					if runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
						return filepath.Join(runtimeDir, "bus"), nil
					}
				}
			}
		}
	}
	return "", fmt.Errorf("no supported unix: transport in D-Bus address %q", addr)
}

// capturePortalScreenshotDBus invokes org.freedesktop.portal.Screenshot.Screenshot
// and awaits org.freedesktop.portal.Request.Response on the SAME D-Bus connection.
// xdg-desktop-portal unicasts Request.Response exclusively to the unique sender
// name that called Screenshot, so separate gdbus call + gdbus monitor processes
// cannot receive it.
func capturePortalScreenshotDBus(ctx context.Context, rawAddr string) (string, error) {
	sockAddr, err := resolveDBusSessionUnixAddr(rawAddr, os.Getenv)
	if err != nil {
		return "", err
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dbusDefaultTimeout)
		defer cancel()
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sockAddr)
	if err != nil {
		return "", fmt.Errorf("dial D-Bus session bus %q: %w", sockAddr, err)
	}
	defer func() { _ = conn.Close() }()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	br := bufio.NewReader(conn)
	if err := dbusAuthExternal(conn, br); err != nil {
		return "", fmt.Errorf("D-Bus SASL auth: %w", err)
	}

	// 1. Hello() registers this connection and returns our unique sender name.
	const helloSerial = 1
	helloMsg := dbusMarshalMethodCall(
		helloSerial,
		"org.freedesktop.DBus",
		"/org/freedesktop/DBus",
		"org.freedesktop.DBus",
		"Hello",
		"",
		nil,
	)
	if _, err := conn.Write(helloMsg); err != nil {
		return "", fmt.Errorf("D-Bus Hello write: %w", err)
	}
	helloReply, err := dbusReadReply(br, helloSerial, nil)
	if err != nil {
		return "", fmt.Errorf("D-Bus Hello: %w", err)
	}
	if _, _, err := dbusDecodeString(helloReply.body, 0, helloReply.byteOrder); err != nil {
		return "", fmt.Errorf("D-Bus Hello reply: %w", err)
	}

	// 2. AddMatch() subscribes to Request.Response BEFORE calling Screenshot so
	// there is no race between the portal emitting Response and our listener.
	const addMatchSerial = 2
	matchRule := "type='signal',interface='org.freedesktop.portal.Request',member='Response'"
	addMatchMsg := dbusMarshalMethodCall(
		addMatchSerial,
		"org.freedesktop.DBus",
		"/org/freedesktop/DBus",
		"org.freedesktop.DBus",
		"AddMatch",
		"s",
		dbusEncodeStringBody(matchRule),
	)
	if _, err := conn.Write(addMatchMsg); err != nil {
		return "", fmt.Errorf("D-Bus AddMatch write: %w", err)
	}
	if _, err := dbusReadReply(br, addMatchSerial, nil); err != nil {
		return "", fmt.Errorf("D-Bus AddMatch: %w", err)
	}

	// 3. Call org.freedesktop.portal.Screenshot.Screenshot("", {"handle_token": tok, "interactive": false}).
	const shotSerial = 3
	handleToken := randomPortalToken()
	shotMsg := dbusMarshalMethodCall(
		shotSerial,
		"org.freedesktop.portal.Desktop",
		"/org/freedesktop/portal/desktop",
		"org.freedesktop.portal.Screenshot",
		"Screenshot",
		"sa{sv}",
		dbusMarshalScreenshotBody(handleToken),
	)
	if _, err := conn.Write(shotMsg); err != nil {
		return "", fmt.Errorf("portal Screenshot write: %w", err)
	}

	var pendingResponses []dbusMsg
	shotReply, err := dbusReadReply(br, shotSerial, func(m dbusMsg) {
		if isPortalResponseSignal(m) && len(pendingResponses) < 16 {
			pendingResponses = append(pendingResponses, m)
		}
	})
	if err != nil {
		return "", fmt.Errorf("portal Screenshot: %w", err)
	}
	reqPath, _, err := dbusDecodeString(shotReply.body, 0, shotReply.byteOrder)
	if err != nil {
		return "", fmt.Errorf("portal Screenshot returned invalid request path: %w", err)
	}
	if reqPath == "" {
		return "", errors.New("portal Screenshot returned empty request path")
	}

	// 4. Await org.freedesktop.portal.Request.Response on reqPath (same connection).
	for _, respMsg := range pendingResponses {
		if isMatchingPortalResponse(respMsg, reqPath, shotReply.sender) {
			return parsePortalScreenshotResponse(respMsg)
		}
	}
	for {
		msg, err := dbusReadMessage(br)
		if err != nil {
			if ctx.Err() != nil {
				return "", fmt.Errorf("waiting for portal Screenshot response: %w", ctx.Err())
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return "", fmt.Errorf("waiting for portal Screenshot response: %w", context.DeadlineExceeded)
			}
			return "", fmt.Errorf("waiting for portal Screenshot response: %w", err)
		}
		if isMatchingPortalResponse(msg, reqPath, shotReply.sender) {
			return parsePortalScreenshotResponse(msg)
		}
	}
}

func isPortalResponseSignal(m dbusMsg) bool {
	return m.msgType == dbusMsgTypeSignal &&
		m.iface == "org.freedesktop.portal.Request" &&
		m.member == "Response"
}

func isMatchingPortalResponse(m dbusMsg, reqPath, expectedSender string) bool {
	if !isPortalResponseSignal(m) || m.path != reqPath {
		return false
	}
	if expectedSender != "" && m.sender != "" && m.sender != expectedSender {
		return false
	}
	return true
}

func dbusAuthExternal(w io.Writer, br *bufio.Reader) error {
	uidHex := hex.EncodeToString([]byte(strconv.Itoa(os.Getuid())))
	var initBuf bytes.Buffer
	initBuf.WriteByte(0) // Mandatory leading NUL byte for Unix credentials.
	initBuf.WriteString("AUTH EXTERNAL ")
	initBuf.WriteString(uidHex)
	initBuf.WriteString("\r\n")
	if _, err := w.Write(initBuf.Bytes()); err != nil {
		return err
	}
	line, err := br.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.HasPrefix(line, "DATA") {
		if _, err := io.WriteString(w, "DATA\r\n"); err != nil {
			return err
		}
		line, err = br.ReadString('\n')
		if err != nil {
			return err
		}
	}
	if !strings.HasPrefix(line, "OK ") {
		return fmt.Errorf("unexpected SASL response: %q", strings.TrimSpace(line))
	}
	_, err = io.WriteString(w, "BEGIN\r\n")
	return err
}

type dbusMsg struct {
	msgType     byte
	serial      uint32
	replySerial uint32
	path        string
	iface       string
	member      string
	errorName   string
	sender      string
	sig         string
	byteOrder   binary.ByteOrder
	body        []byte
}

func dbusReadReply(br *bufio.Reader, wantSerial uint32, onOther func(dbusMsg)) (dbusMsg, error) {
	for {
		msg, err := dbusReadMessage(br)
		if err != nil {
			return dbusMsg{}, err
		}
		if msg.replySerial == wantSerial {
			if msg.msgType == dbusMsgTypeMethodReturn {
				return msg, nil
			}
			if msg.msgType == dbusMsgTypeError {
				detail := msg.errorName
				if text, _, decErr := dbusDecodeString(msg.body, 0, msg.byteOrder); decErr == nil && text != "" {
					detail += ": " + text
				}
				return dbusMsg{}, errors.New(detail)
			}
		}
		if onOther != nil {
			onOther(msg)
		}
	}
}

func dbusAlignUp(off, align int) int {
	if align <= 1 {
		return off
	}
	rem := off % align
	if rem == 0 {
		return off
	}
	return off + (align - rem)
}

func dbusPadBuf(b *bytes.Buffer, align int) {
	if align <= 1 {
		return
	}
	rem := b.Len() % align
	if rem == 0 {
		return
	}
	for i := 0; i < align-rem; i++ {
		b.WriteByte(0)
	}
}

func dbusWriteString(b *bytes.Buffer, s string) {
	dbusPadBuf(b, 4)
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(s)))
	b.Write(lenBuf[:])
	b.WriteString(s)
	b.WriteByte(0)
}

func dbusWriteSig(b *bytes.Buffer, sig string) {
	b.WriteByte(byte(len(sig)))
	b.WriteString(sig)
	b.WriteByte(0)
}

func dbusWriteHeaderFieldString(b *bytes.Buffer, code byte, sig, val string) {
	dbusPadBuf(b, 8)
	b.WriteByte(code)
	dbusWriteSig(b, sig)
	if sig == "g" {
		dbusWriteSig(b, val)
		return
	}
	dbusWriteString(b, val)
}

func dbusMarshalMethodCall(serial uint32, dest, path, iface, member, sig string, body []byte) []byte {
	var fields bytes.Buffer
	dbusWriteHeaderFieldString(&fields, dbusFieldPath, "o", path)
	if iface != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldInterface, "s", iface)
	}
	dbusWriteHeaderFieldString(&fields, dbusFieldMember, "s", member)
	if dest != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldDestination, "s", dest)
	}
	if sig != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldSignature, "g", sig)
	}

	var out bytes.Buffer
	out.Grow(16 + fields.Len() + 8 + len(body))
	var fixed [16]byte
	fixed[0] = 'l'
	fixed[1] = dbusMsgTypeMethodCall
	fixed[2] = 0
	fixed[3] = 1
	binary.LittleEndian.PutUint32(fixed[4:8], uint32(len(body)))
	binary.LittleEndian.PutUint32(fixed[8:12], serial)
	binary.LittleEndian.PutUint32(fixed[12:16], uint32(fields.Len()))
	out.Write(fixed[:])
	out.Write(fields.Bytes())
	dbusPadBuf(&out, 8)
	out.Write(body)
	return out.Bytes()
}

func dbusEncodeStringBody(s string) []byte {
	var b bytes.Buffer
	dbusWriteString(&b, s)
	return b.Bytes()
}

func dbusMarshalScreenshotBody(handleToken string) []byte {
	var b bytes.Buffer
	// parent_window: ""
	dbusWriteString(&b, "")
	// options: a{sv}
	dbusPadBuf(&b, 4)
	lenOff := b.Len()
	b.Write([]byte{0, 0, 0, 0})
	dbusPadBuf(&b, 8)
	elemStart := b.Len()

	// Entry 1: "handle_token" -> variant("s", handleToken)
	dbusPadBuf(&b, 8)
	dbusWriteString(&b, "handle_token")
	dbusWriteSig(&b, "s")
	dbusWriteString(&b, handleToken)

	// Entry 2: "interactive" -> variant("b", false)
	dbusPadBuf(&b, 8)
	dbusWriteString(&b, "interactive")
	dbusWriteSig(&b, "b")
	dbusPadBuf(&b, 4)
	b.Write([]byte{0, 0, 0, 0})

	raw := b.Bytes()
	binary.LittleEndian.PutUint32(raw[lenOff:lenOff+4], uint32(len(raw)-elemStart))
	return raw
}

func dbusReadMessage(r io.Reader) (dbusMsg, error) {
	var hdr [16]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return dbusMsg{}, err
	}
	var bo binary.ByteOrder
	switch hdr[0] {
	case 'l':
		bo = binary.LittleEndian
	case 'B':
		bo = binary.BigEndian
	default:
		return dbusMsg{}, fmt.Errorf("invalid D-Bus endian byte %q", hdr[0])
	}
	bodyLen := bo.Uint32(hdr[4:8])
	serial := bo.Uint32(hdr[8:12])
	fieldsLen := bo.Uint32(hdr[12:16])
	if fieldsLen > dbusMaxHeaderBytes {
		return dbusMsg{}, fmt.Errorf("D-Bus header fields too large: %d", fieldsLen)
	}
	if bodyLen > dbusMaxBodyBytes {
		return dbusMsg{}, fmt.Errorf("D-Bus body too large: %d", bodyLen)
	}
	hdrPad := (8 - (fieldsLen % 8)) % 8
	fieldsAndPad := make([]byte, fieldsLen+hdrPad)
	if _, err := io.ReadFull(r, fieldsAndPad); err != nil {
		return dbusMsg{}, err
	}
	var body []byte
	if bodyLen > 0 {
		body = make([]byte, bodyLen)
		if _, err := io.ReadFull(r, body); err != nil {
			return dbusMsg{}, err
		}
	}

	msg := dbusMsg{
		msgType:   hdr[1],
		serial:    serial,
		byteOrder: bo,
		body:      body,
	}
	fieldsBuf := fieldsAndPad[:fieldsLen]
	off := 0
	for off < len(fieldsBuf) {
		off = dbusAlignUp(off, 8)
		if off >= len(fieldsBuf) {
			break
		}
		code := fieldsBuf[off]
		off++
		sig, nextOff, err := dbusDecodeSig(fieldsBuf, off)
		if err != nil {
			return dbusMsg{}, err
		}
		off = nextOff
		switch code {
		case dbusFieldPath:
			msg.path, off, err = dbusDecodeString(fieldsBuf, off, bo)
		case dbusFieldInterface:
			msg.iface, off, err = dbusDecodeString(fieldsBuf, off, bo)
		case dbusFieldMember:
			msg.member, off, err = dbusDecodeString(fieldsBuf, off, bo)
		case dbusFieldErrorName:
			msg.errorName, off, err = dbusDecodeString(fieldsBuf, off, bo)
		case dbusFieldReplySerial:
			msg.replySerial, off, err = dbusDecodeUint32(fieldsBuf, off, bo)
		case dbusFieldSender:
			msg.sender, off, err = dbusDecodeString(fieldsBuf, off, bo)
		case dbusFieldSignature:
			msg.sig, off, err = dbusDecodeSig(fieldsBuf, off)
		default:
			off, err = dbusSkipValue(fieldsBuf, off, sig, bo, 0)
		}
		if err != nil {
			return dbusMsg{}, err
		}
	}
	return msg, nil
}

func dbusDecodeUint32(buf []byte, off int, bo binary.ByteOrder) (uint32, int, error) {
	off = dbusAlignUp(off, 4)
	if off+4 > len(buf) {
		return 0, off, io.ErrUnexpectedEOF
	}
	return bo.Uint32(buf[off : off+4]), off + 4, nil
}

func dbusDecodeString(buf []byte, off int, bo binary.ByteOrder) (string, int, error) {
	n, off, err := dbusDecodeUint32(buf, off, bo)
	if err != nil {
		return "", off, err
	}
	if uint64(n) >= uint64(len(buf)-off) {
		return "", off, io.ErrUnexpectedEOF
	}
	end := off + int(n)
	return string(buf[off:end]), end + 1, nil
}

func dbusDecodeSig(buf []byte, off int) (string, int, error) {
	if off >= len(buf) {
		return "", off, io.ErrUnexpectedEOF
	}
	n := int(buf[off])
	off++
	end := off + n
	if end+1 > len(buf) {
		return "", off, io.ErrUnexpectedEOF
	}
	return string(buf[off:end]), end + 1, nil
}

func dbusTypeAlign(sig string) int {
	if sig == "" {
		return 1
	}
	switch sig[0] {
	case 'y', 'g', 'v':
		return 1
	case 'n', 'q':
		return 2
	case 'b', 'i', 'u', 'h', 's', 'o', 'a':
		return 4
	case 'x', 't', 'd', '(', '{':
		return 8
	default:
		return 1
	}
}

func dbusSkipValue(buf []byte, off int, sig string, bo binary.ByteOrder, depth int) (int, error) {
	if depth > 32 {
		return off, errors.New("D-Bus signature nesting exceeds limit")
	}
	if sig == "" {
		return off, errors.New("empty D-Bus type signature")
	}
	switch sig[0] {
	case 'y':
		if off+1 > len(buf) {
			return off, io.ErrUnexpectedEOF
		}
		return off + 1, nil
	case 'n', 'q':
		off = dbusAlignUp(off, 2)
		if off+2 > len(buf) {
			return off, io.ErrUnexpectedEOF
		}
		return off + 2, nil
	case 'b', 'i', 'u', 'h':
		off = dbusAlignUp(off, 4)
		if off+4 > len(buf) {
			return off, io.ErrUnexpectedEOF
		}
		return off + 4, nil
	case 'x', 't', 'd':
		off = dbusAlignUp(off, 8)
		if off+8 > len(buf) {
			return off, io.ErrUnexpectedEOF
		}
		return off + 8, nil
	case 's', 'o':
		_, next, err := dbusDecodeString(buf, off, bo)
		return next, err
	case 'g':
		_, next, err := dbusDecodeSig(buf, off)
		return next, err
	case 'v':
		innerSig, next, err := dbusDecodeSig(buf, off)
		if err != nil {
			return next, err
		}
		return dbusSkipValue(buf, next, innerSig, bo, depth+1)
	case 'a':
		if len(sig) < 2 {
			return off, fmt.Errorf("malformed D-Bus array signature %q", sig)
		}
		byteLen, next, err := dbusDecodeUint32(buf, off, bo)
		if err != nil {
			return next, err
		}
		next = dbusAlignUp(next, dbusTypeAlign(sig[1:]))
		if next > len(buf) || uint64(byteLen) > uint64(len(buf)-next) {
			return next, io.ErrUnexpectedEOF
		}
		return next + int(byteLen), nil
	case '(', '{':
		closeChar := byte(')')
		if sig[0] == '{' {
			closeChar = '}'
		}
		off = dbusAlignUp(off, 8)
		pos := 1
		for pos < len(sig) && sig[pos] != closeChar {
			endPos := dbusCompleteTypeEnd(sig, pos)
			if endPos <= pos {
				return off, fmt.Errorf("malformed D-Bus signature %q", sig)
			}
			var err error
			off, err = dbusSkipValue(buf, off, sig[pos:endPos], bo, depth+1)
			if err != nil {
				return off, err
			}
			pos = endPos
		}
		if pos >= len(sig) || sig[pos] != closeChar {
			return off, fmt.Errorf("unterminated D-Bus container signature %q", sig)
		}
		return off, nil
	default:
		return off, fmt.Errorf("unsupported D-Bus signature %q", sig)
	}
}

func dbusCompleteTypeEnd(sig string, start int) int {
	if start >= len(sig) {
		return start
	}
	switch sig[start] {
	case 'a':
		return dbusCompleteTypeEnd(sig, start+1)
	case '(':
		depth := 0
		for i := start; i < len(sig); i++ {
			if sig[i] == '(' {
				depth++
			} else if sig[i] == ')' {
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return start
	case '{':
		depth := 0
		for i := start; i < len(sig); i++ {
			if sig[i] == '{' {
				depth++
			} else if sig[i] == '}' {
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return start
	default:
		return start + 1
	}
}

func parsePortalScreenshotResponse(msg dbusMsg) (string, error) {
	bo := msg.byteOrder
	respCode, off, err := dbusDecodeUint32(msg.body, 0, bo)
	if err != nil {
		return "", fmt.Errorf("decode portal Screenshot response code: %w", err)
	}
	switch respCode {
	case 0:
		// Success.
	case 1:
		return "", errors.New("portal Screenshot cancelled by user")
	default:
		return "", fmt.Errorf("portal Screenshot failed with response code %d", respCode)
	}

	dictLen, off, err := dbusDecodeUint32(msg.body, off, bo)
	if err != nil {
		return "", fmt.Errorf("decode portal Screenshot results dict: %w", err)
	}
	off = dbusAlignUp(off, 8)
	if off > len(msg.body) || uint64(dictLen) > uint64(len(msg.body)-off) {
		return "", io.ErrUnexpectedEOF
	}
	dictEnd := off + int(dictLen)

	var uri string
	for off < dictEnd {
		off = dbusAlignUp(off, 8)
		if off >= dictEnd {
			break
		}
		var key, valSig string
		key, off, err = dbusDecodeString(msg.body, off, bo)
		if err != nil {
			return "", fmt.Errorf("decode portal results key: %w", err)
		}
		valSig, off, err = dbusDecodeSig(msg.body, off)
		if err != nil {
			return "", fmt.Errorf("decode portal results variant sig: %w", err)
		}
		if key == "uri" && valSig == "s" {
			uri, off, err = dbusDecodeString(msg.body, off, bo)
			if err != nil {
				return "", fmt.Errorf("decode portal Screenshot uri: %w", err)
			}
		} else {
			off, err = dbusSkipValue(msg.body, off, valSig, bo, 0)
			if err != nil {
				return "", fmt.Errorf("skip portal results key %q (%s): %w", key, valSig, err)
			}
		}
	}
	if uri == "" {
		return "", errors.New("portal Screenshot response did not contain a uri")
	}
	return parsePortalLocalFileURI(uri)
}

func parsePortalLocalFileURI(rawURI string) (string, error) {
	u, err := url.Parse(rawURI)
	if err != nil {
		return "", fmt.Errorf("portal Screenshot returned invalid uri %q: %w", rawURI, err)
	}
	if u.Scheme != "file" {
		return "", fmt.Errorf("portal Screenshot returned non-file uri %q", rawURI)
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", fmt.Errorf("portal Screenshot returned non-local file uri host %q", u.Host)
	}
	if u.Path == "" || !filepath.IsAbs(u.Path) {
		return "", fmt.Errorf("portal Screenshot returned non-absolute file uri path %q", u.Path)
	}
	cleanPath := filepath.Clean(u.Path)
	if !filepath.IsAbs(cleanPath) {
		return "", fmt.Errorf("portal Screenshot returned invalid path %q", cleanPath)
	}
	info, err := os.Lstat(cleanPath)
	if err != nil {
		return "", fmt.Errorf("portal Screenshot stat %q: %w", cleanPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("portal Screenshot path %q is not a regular file (mode %s)", cleanPath, info.Mode())
	}
	return cleanPath, nil
}
