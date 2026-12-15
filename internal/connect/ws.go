// SPDX-License-Identifier: AGPL-3.0-only
package connect

// 최소 RFC 6455 WebSocket 서버(표준 라이브러리만 사용): 텍스트 메시지,
// 조각화, 핑/퐁, 종료 코드를 처리한다. 바이너리 프레임과
// 256KiB를 넘는 메시지는 계약 8.5.1에 따라 거부한다.

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
const wsMaxMessage = 256 * 1024

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	mu   sync.Mutex
}

func wsUpgrade(w http.ResponseWriter, r *http.Request, subprotocol string) (*wsConn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		return nil, errors.New("not a websocket request")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		return nil, errors.New("missing key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("hijack unsupported")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	h := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	var b strings.Builder
	b.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n")
	if subprotocol != "" {
		b.WriteString("Sec-WebSocket-Protocol: " + subprotocol + "\r\n")
	}
	b.WriteString("\r\n")
	if _, err := brw.WriteString(b.String()); err != nil {
		conn.Close()
		return nil, err
	}
	if err := brw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, br: brw.Reader}, nil
}

// readMessage는 완성된 텍스트 메시지를 반환한다. 종료 프레임은
// 상대 코드와 함께 errWSClose로 드러난다.
type errWSClose struct{ code int }

func (e errWSClose) Error() string { return "websocket closed" }

func (c *wsConn) readMessage() ([]byte, error) {
	var msg []byte
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch op {
		case 0x9: // 핑
			_ = c.writeFrame(0xA, payload)
		case 0xA: // 퐁: 생존 확인은 읽기 마감 시간을 거는 쪽에서 처리한다
		case 0x8: // 종료
			code := 1000
			if len(payload) >= 2 {
				code = int(binary.BigEndian.Uint16(payload))
			}
			_ = c.writeClose(1000)
			return nil, errWSClose{code}
		case 0x2: // 바이너리는 허용하지 않는다
			_ = c.writeClose(1003)
			return nil, errWSClose{1003}
		case 0x1, 0x0:
			msg = append(msg, payload...)
			if len(msg) > wsMaxMessage {
				_ = c.writeClose(1009)
				return nil, errWSClose{1009}
			}
			if fin {
				return msg, nil
			}
		default:
			_ = c.writeClose(1002)
			return nil, errWSClose{1002}
		}
	}
}

func (c *wsConn) readFrame() (bool, int, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin := hdr[0]&0x80 != 0
	op := int(hdr[0] & 0x0f)
	masked := hdr[1]&0x80 != 0
	length := int64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil { return false, 0, nil, err }
		length = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil { return false, 0, nil, err }
		length = int64(binary.BigEndian.Uint64(b[:]))
	}
	if length < 0 || length > wsMaxMessage {
		_ = c.writeClose(1009)
		return false, 0, nil, errWSClose{1009}
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil { return false, 0, nil, err }
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, op, payload, nil
}

func (c *wsConn) writeFrame(op int, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var hdr []byte
	hdr = append(hdr, 0x80|byte(op))
	switch {
	case len(payload) < 126:
		hdr = append(hdr, byte(len(payload)))
	case len(payload) <= 0xffff:
		hdr = append(hdr, 126, byte(len(payload)>>8), byte(len(payload)))
	default:
		hdr = append(hdr, 127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(len(payload)))
		hdr = append(hdr, b[:]...)
	}
	c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	_, err := c.conn.Write(payload)
	return err
}

func (c *wsConn) writeText(data []byte) error { return c.writeFrame(0x1, data) }
func (c *wsConn) writePing() error           { return c.writeFrame(0x9, nil) }
func (c *wsConn) writeClose(code int) error {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], uint16(code))
	return c.writeFrame(0x8, b[:])
}
func (c *wsConn) close() { c.conn.Close() }
func (c *wsConn) setReadDeadline(t time.Time) { c.conn.SetReadDeadline(t) }
