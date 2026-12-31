package fingerprint

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
)

const (
	maxTLSRecordBytes   = 18 << 10
	maxClientHelloBytes = 128 << 10
)

type clientHello struct {
	ja4  string
	alpn []string
}

type clientHelloConn struct {
	net.Conn
	connection *Connection
	once       sync.Once
	replay     bytes.Reader
}

func (c *clientHelloConn) Read(buffer []byte) (int, error) {
	if len(buffer) == 0 {
		return 0, nil
	}
	c.once.Do(c.capture)
	if c.replay.Len() > 0 {
		return c.replay.Read(buffer)
	}
	return c.Conn.Read(buffer)
}

func (c *clientHelloConn) capture() {
	var wire bytes.Buffer
	var handshake bytes.Buffer
	for wire.Len() < maxClientHelloBytes {
		var header [5]byte
		n, err := io.ReadFull(c.Conn, header[:])
		wire.Write(header[:n])
		if err != nil {
			break
		}
		length := int(binary.BigEndian.Uint16(header[3:5]))
		if header[0] != 22 || length <= 0 || length > maxTLSRecordBytes || wire.Len()+length > maxClientHelloBytes {
			break
		}
		payload := make([]byte, length)
		n, err = io.ReadFull(c.Conn, payload)
		wire.Write(payload[:n])
		if err != nil {
			break
		}
		handshake.Write(payload)
		data := handshake.Bytes()
		if len(data) < 4 {
			continue
		}
		if data[0] != 1 {
			break
		}
		helloLength := int(data[1])<<16 | int(data[2])<<8 | int(data[3])
		if helloLength <= 0 || helloLength+4 > maxClientHelloBytes {
			break
		}
		if len(data) < helloLength+4 {
			continue
		}
		if hello, err := parseClientHello(data[4 : 4+helloLength]); err == nil {
			c.connection.setHello(hello)
		}
		break
	}
	c.replay.Reset(wire.Bytes())
}

type helloCursor struct {
	data []byte
	off  int
}

func (c *helloCursor) take(length int) ([]byte, bool) {
	if length < 0 || c.off > len(c.data)-length {
		return nil, false
	}
	value := c.data[c.off : c.off+length]
	c.off += length
	return value, true
}

func (c *helloCursor) u8() (byte, bool) {
	value, ok := c.take(1)
	if !ok {
		return 0, false
	}
	return value[0], true
}

func (c *helloCursor) u16() (uint16, bool) {
	value, ok := c.take(2)
	if !ok {
		return 0, false
	}
	return binary.BigEndian.Uint16(value), true
}

func parseClientHello(data []byte) (*clientHello, error) {
	cursor := helloCursor{data: data}
	legacyVersion, ok := cursor.u16()
	if !ok {
		return nil, io.ErrUnexpectedEOF
	}
	if _, ok := cursor.take(32); !ok {
		return nil, io.ErrUnexpectedEOF
	}
	sessionLength, ok := cursor.u8()
	if !ok {
		return nil, io.ErrUnexpectedEOF
	}
	if _, ok := cursor.take(int(sessionLength)); !ok {
		return nil, io.ErrUnexpectedEOF
	}
	cipherBytes, ok := cursor.u16()
	if !ok || cipherBytes%2 != 0 {
		return nil, errorsForHello("invalid cipher suite vector")
	}
	cipherData, ok := cursor.take(int(cipherBytes))
	if !ok {
		return nil, io.ErrUnexpectedEOF
	}
	ciphers := uint16List(cipherData)
	compressionLength, ok := cursor.u8()
	if !ok {
		return nil, io.ErrUnexpectedEOF
	}
	if _, ok := cursor.take(int(compressionLength)); !ok {
		return nil, io.ErrUnexpectedEOF
	}

	var extensions []uint16
	var signatureAlgorithms []uint16
	var supportedVersions []uint16
	var alpn []string
	hasSNI := false
	if cursor.off < len(data) {
		extensionBytes, ok := cursor.u16()
		if !ok || int(extensionBytes) != len(data)-cursor.off {
			return nil, errorsForHello("invalid extension vector")
		}
		extensionData, _ := cursor.take(int(extensionBytes))
		extensionCursor := helloCursor{data: extensionData}
		for extensionCursor.off < len(extensionData) {
			id, ok := extensionCursor.u16()
			if !ok {
				return nil, io.ErrUnexpectedEOF
			}
			length, ok := extensionCursor.u16()
			if !ok {
				return nil, io.ErrUnexpectedEOF
			}
			value, ok := extensionCursor.take(int(length))
			if !ok {
				return nil, io.ErrUnexpectedEOF
			}
			extensions = append(extensions, id)
			switch id {
			case 0:
				hasSNI = true
			case 13:
				signatureAlgorithms = parseUint16Vector(value)
			case 16:
				alpn = parseALPN(value)
			case 43:
				supportedVersions = parseSupportedVersions(value)
			}
		}
	}

	return &clientHello{
		ja4:  makeJA4(legacyVersion, hasSNI, ciphers, extensions, signatureAlgorithms, supportedVersions, alpn),
		alpn: alpn,
	}, nil
}

func errorsForHello(message string) error { return fmt.Errorf("client hello: %s", message) }

func uint16List(data []byte) []uint16 {
	values := make([]uint16, 0, len(data)/2)
	for len(data) >= 2 {
		values = append(values, binary.BigEndian.Uint16(data[:2]))
		data = data[2:]
	}
	return values
}

func parseUint16Vector(data []byte) []uint16 {
	if len(data) < 2 {
		return nil
	}
	length := int(binary.BigEndian.Uint16(data[:2]))
	if length%2 != 0 || length != len(data)-2 {
		return nil
	}
	return uint16List(data[2:])
}

func parseSupportedVersions(data []byte) []uint16 {
	if len(data) < 1 || int(data[0]) != len(data)-1 || data[0]%2 != 0 {
		return nil
	}
	return uint16List(data[1:])
}

func parseALPN(data []byte) []string {
	if len(data) < 2 || int(binary.BigEndian.Uint16(data[:2])) != len(data)-2 {
		return nil
	}
	data = data[2:]
	protocols := make([]string, 0, 2)
	for len(data) > 0 {
		length := int(data[0])
		data = data[1:]
		if length == 0 || length > len(data) {
			return nil
		}
		protocols = append(protocols, string(data[:length]))
		data = data[length:]
	}
	return protocols
}

func makeJA4(legacyVersion uint16, hasSNI bool, ciphers, extensions, signatureAlgorithms, supportedVersions []uint16, alpn []string) string {
	ciphers = withoutGREASE(ciphers)
	extensions = withoutGREASE(extensions)
	signatureAlgorithms = withoutGREASE(signatureAlgorithms)
	supportedVersions = withoutGREASE(supportedVersions)

	version := legacyVersion
	for _, candidate := range supportedVersions {
		if candidate > version {
			version = candidate
		}
	}
	sni := "i"
	if hasSNI {
		sni = "d"
	}
	a := "t" + ja4Version(version) + sni + twoDigitCount(len(ciphers)) + twoDigitCount(len(extensions)) + alpnCode(alpn)

	sortedCiphers := append([]uint16(nil), ciphers...)
	sort.Slice(sortedCiphers, func(i, j int) bool { return sortedCiphers[i] < sortedCiphers[j] })
	b := listHash(sortedCiphers, nil, false)

	hashedExtensions := make([]uint16, 0, len(extensions))
	for _, extension := range extensions {
		if extension != 0 && extension != 16 {
			hashedExtensions = append(hashedExtensions, extension)
		}
	}
	sort.Slice(hashedExtensions, func(i, j int) bool { return hashedExtensions[i] < hashedExtensions[j] })
	c := listHash(hashedExtensions, signatureAlgorithms, true)
	return a + "_" + b + "_" + c
}

func withoutGREASE(values []uint16) []uint16 {
	filtered := make([]uint16, 0, len(values))
	for _, value := range values {
		if !isGREASE(value) {
			filtered = append(filtered, value)
		}
	}
	return filtered
}

func isGREASE(value uint16) bool {
	return byte(value>>8) == byte(value) && byte(value)&0x0f == 0x0a
}

func ja4Version(version uint16) string {
	switch version {
	case 0x0304:
		return "13"
	case 0x0303:
		return "12"
	case 0x0302:
		return "11"
	case 0x0301:
		return "10"
	case 0x0300:
		return "s3"
	case 0x0002:
		return "s2"
	default:
		return "00"
	}
}

func twoDigitCount(count int) string {
	if count > 99 {
		count = 99
	}
	return fmt.Sprintf("%02d", count)
}

func alpnCode(protocols []string) string {
	if len(protocols) == 0 || len(protocols[0]) == 0 {
		return "00"
	}
	protocol := []byte(protocols[0])
	first, last := protocol[0], protocol[len(protocol)-1]
	if asciiAlphaNumeric(first) && asciiAlphaNumeric(last) {
		return string([]byte{first, last})
	}
	hexValue := hex.EncodeToString(protocol)
	return string([]byte{hexValue[0], hexValue[len(hexValue)-1]})
}

func asciiAlphaNumeric(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

func listHash(primary, secondary []uint16, appendSecondary bool) string {
	if len(primary) == 0 {
		return "000000000000"
	}
	var builder strings.Builder
	writeHexList(&builder, primary)
	if appendSecondary && len(secondary) > 0 {
		builder.WriteByte('_')
		writeHexList(&builder, secondary)
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return hex.EncodeToString(sum[:])[:12]
}

func writeHexList(builder *strings.Builder, values []uint16) {
	for index, value := range values {
		if index > 0 {
			builder.WriteByte(',')
		}
		fmt.Fprintf(builder, "%04x", value)
	}
}
