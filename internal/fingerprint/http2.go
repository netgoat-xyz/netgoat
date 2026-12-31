package fingerprint

import (
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"net"
	"strings"

	"golang.org/x/net/http2/hpack"
)

const (
	http2Preface        = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	maxCapturedFrame    = 1 << 20
	maxHeaderBlockBytes = 256 << 10
)

type h2Fingerprint struct {
	buffer       []byte
	prefaceSeen  bool
	settings     []string
	settingsSeen bool
	windowUpdate uint32
	priorities   []string
	headerBlock  []byte
	headerStream uint32
	pseudoOrder  []string
	complete     bool
	invalid      bool
}

func (f *h2Fingerprint) feed(data []byte) {
	if f == nil || f.complete || f.invalid || len(data) == 0 {
		return
	}
	if len(f.buffer)+len(data) > maxCapturedFrame+maxHeaderBlockBytes {
		f.invalid = true
		f.buffer = nil
		return
	}
	f.buffer = append(f.buffer, data...)
	if !f.prefaceSeen {
		if len(f.buffer) < len(http2Preface) {
			return
		}
		if string(f.buffer[:len(http2Preface)]) != http2Preface {
			f.invalid = true
			f.buffer = nil
			return
		}
		f.buffer = f.buffer[len(http2Preface):]
		f.prefaceSeen = true
	}

	for len(f.buffer) >= 9 && !f.complete && !f.invalid {
		length := int(f.buffer[0])<<16 | int(f.buffer[1])<<8 | int(f.buffer[2])
		if length > maxCapturedFrame {
			f.invalid = true
			break
		}
		if len(f.buffer) < 9+length {
			break
		}
		frameType := f.buffer[3]
		flags := f.buffer[4]
		streamID := binary.BigEndian.Uint32(f.buffer[5:9]) & 0x7fffffff
		payload := f.buffer[9 : 9+length]
		f.consumeFrame(frameType, flags, streamID, payload)
		f.buffer = f.buffer[9+length:]
	}
}

func (f *h2Fingerprint) consumeFrame(frameType, flags byte, streamID uint32, payload []byte) {
	switch frameType {
	case 4: // SETTINGS
		if streamID != 0 || flags&0x1 != 0 || f.settingsSeen {
			return
		}
		f.settingsSeen = true
		if len(payload)%6 != 0 {
			f.invalid = true
			return
		}
		for len(payload) >= 6 {
			id := binary.BigEndian.Uint16(payload[:2])
			value := binary.BigEndian.Uint32(payload[2:6])
			f.settings = append(f.settings, fmt.Sprintf("%d:%d", id, value))
			payload = payload[6:]
		}
	case 8: // WINDOW_UPDATE
		if streamID == 0 && len(payload) == 4 && f.windowUpdate == 0 {
			f.windowUpdate = binary.BigEndian.Uint32(payload) & 0x7fffffff
		}
	case 2: // PRIORITY
		if streamID != 0 && len(payload) == 5 {
			dependency := binary.BigEndian.Uint32(payload[:4])
			exclusive := dependency >> 31
			f.priorities = append(f.priorities, fmt.Sprintf("%d:%d:%d:%d", streamID, exclusive, dependency&0x7fffffff, int(payload[4])+1))
		}
	case 1: // HEADERS
		if f.headerStream != 0 || len(f.pseudoOrder) != 0 || streamID == 0 {
			return
		}
		fragment, ok := headerFragment(flags, payload)
		if !ok {
			f.invalid = true
			return
		}
		f.headerStream = streamID
		f.appendHeaderBlock(fragment)
		if flags&0x4 != 0 {
			f.finishHeaders()
		}
	case 9: // CONTINUATION
		if f.headerStream == 0 || streamID != f.headerStream {
			return
		}
		f.appendHeaderBlock(payload)
		if flags&0x4 != 0 {
			f.finishHeaders()
		}
	}
}

func headerFragment(flags byte, payload []byte) ([]byte, bool) {
	padLength := 0
	if flags&0x8 != 0 {
		if len(payload) == 0 {
			return nil, false
		}
		padLength = int(payload[0])
		payload = payload[1:]
	}
	if flags&0x20 != 0 {
		if len(payload) < 5 {
			return nil, false
		}
		payload = payload[5:]
	}
	if padLength > len(payload) {
		return nil, false
	}
	return payload[:len(payload)-padLength], true
}

func (f *h2Fingerprint) appendHeaderBlock(fragment []byte) {
	if len(f.headerBlock)+len(fragment) > maxHeaderBlockBytes {
		f.invalid = true
		return
	}
	f.headerBlock = append(f.headerBlock, fragment...)
}

func (f *h2Fingerprint) finishHeaders() {
	decoder := hpack.NewDecoder(4096, func(field hpack.HeaderField) {
		if !field.IsPseudo() {
			return
		}
		switch field.Name {
		case ":method":
			f.pseudoOrder = append(f.pseudoOrder, "m")
		case ":authority":
			f.pseudoOrder = append(f.pseudoOrder, "a")
		case ":scheme":
			f.pseudoOrder = append(f.pseudoOrder, "s")
		case ":path":
			f.pseudoOrder = append(f.pseudoOrder, "p")
		}
	})
	if _, err := decoder.Write(f.headerBlock); err != nil || decoder.Close() != nil || len(f.pseudoOrder) == 0 {
		f.invalid = true
		return
	}
	f.complete = true
	f.headerBlock = nil
}

func (f *h2Fingerprint) String() string {
	settings := "0"
	if len(f.settings) > 0 {
		settings = strings.Join(f.settings, ";")
	}
	priorities := "0"
	if len(f.priorities) > 0 {
		priorities = strings.Join(f.priorities, ",")
	}
	return fmt.Sprintf("%s|%d|%s|%s", settings, f.windowUpdate, priorities, strings.Join(f.pseudoOrder, ","))
}

type http2CaptureConn struct {
	net.Conn
	connection *Connection
}

func (c *http2CaptureConn) Read(buffer []byte) (int, error) {
	n, err := c.Conn.Read(buffer)
	if n > 0 {
		c.connection.feedHTTP2(buffer[:n])
	}
	return n, err
}

func (c *http2CaptureConn) ConnectionState() tls.ConnectionState {
	return c.Conn.(*tls.Conn).ConnectionState()
}
