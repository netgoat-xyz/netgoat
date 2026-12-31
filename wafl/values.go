package wafl

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// IPBytes is the canonical big-endian representation of an IPv4 or IPv6
// address (4 or 16 bytes).
type IPBytes []byte

// Cidr is a network prefix and its address bytes.
type Cidr struct {
	Bytes  IPBytes `json:"bytes"`
	Prefix int     `json:"prefix"`
}

const maxSafeInteger = float64(1<<53 - 1)

// ParseIPv4 parses a dotted-quad IPv4 address.
func ParseIPv4(input string) IPBytes {
	parts := strings.Split(input, ".")
	if len(parts) != 4 {
		return nil
	}
	out := make(IPBytes, 4)
	for i, part := range parts {
		if len(part) < 1 || len(part) > 3 {
			return nil
		}
		for j := 0; j < len(part); j++ {
			if part[j] < '0' || part[j] > '9' {
				return nil
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil || n > 255 {
			return nil
		}
		out[i] = byte(n)
	}
	return out
}

func isHexGroup(g string) bool {
	if len(g) < 1 || len(g) > 4 {
		return false
	}
	for i := 0; i < len(g); i++ {
		c := g[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ParseIPv6 parses an IPv6 address including compressed and embedded-IPv4
// forms. Zone identifiers are rejected because they are not policy-relevant.
func ParseIPv6(input string) IPBytes {
	if !strings.Contains(input, ":") || strings.Contains(input, "%") {
		return nil
	}
	parts := strings.Split(input, "::")
	if len(parts) > 2 {
		return nil
	}

	var left, right []string
	compressed := len(parts) == 2
	if compressed {
		if parts[0] != "" {
			left = strings.Split(parts[0], ":")
		}
		if parts[1] != "" {
			right = strings.Split(parts[1], ":")
		}
	} else {
		right = strings.Split(input, ":")
	}

	expandIPv4Tail := func(groups []string) ([]string, bool) {
		if len(groups) == 0 {
			return groups, true
		}
		last := groups[len(groups)-1]
		if !strings.Contains(last, ".") {
			return groups, true
		}
		v4 := ParseIPv4(last)
		if v4 == nil {
			return nil, false
		}
		hi := (uint32(v4[0]) << 8) | uint32(v4[1])
		lo := (uint32(v4[2]) << 8) | uint32(v4[3])
		out := append([]string(nil), groups[:len(groups)-1]...)
		out = append(out, fmt.Sprintf("%x", hi), fmt.Sprintf("%x", lo))
		return out, true
	}

	if compressed {
		var ok bool
		left, ok = expandIPv4Tail(left)
		if !ok {
			return nil
		}
		right, ok = expandIPv4Tail(right)
		if !ok {
			return nil
		}
		missing := 8 - len(left) - len(right)
		if missing < 1 {
			return nil
		}
		groups := make([]string, 0, 8)
		groups = append(groups, left...)
		for i := 0; i < missing; i++ {
			groups = append(groups, "0")
		}
		groups = append(groups, right...)
		if len(groups) != 8 {
			return nil
		}
		return parseIPv6Groups(groups)
	}

	var ok bool
	right, ok = expandIPv4Tail(right)
	if !ok || len(right) != 8 {
		return nil
	}
	return parseIPv6Groups(right)
}

func parseIPv6Groups(groups []string) IPBytes {
	if len(groups) != 8 {
		return nil
	}
	for _, g := range groups {
		if !isHexGroup(g) {
			return nil
		}
	}
	out := make(IPBytes, 16)
	for i, g := range groups {
		value, err := strconv.ParseUint(g, 16, 16)
		if err != nil {
			return nil
		}
		out[i*2] = byte(value >> 8)
		out[i*2+1] = byte(value)
	}
	return out
}

// ParseIP parses an IPv4 or IPv6 address.
func ParseIP(input string) IPBytes {
	if bytes := ParseIPv4(input); bytes != nil {
		return bytes
	}
	return ParseIPv6(input)
}

// ParseCidr parses an IP address followed by /prefix.
func ParseCidr(input string) *Cidr {
	slash := strings.LastIndex(input, "/")
	if slash < 0 {
		return nil
	}
	bytes := ParseIP(input[:slash])
	if bytes == nil {
		return nil
	}
	prefixText := input[slash+1:]
	if len(prefixText) < 1 || len(prefixText) > 3 {
		return nil
	}
	for i := 0; i < len(prefixText); i++ {
		if prefixText[i] < '0' || prefixText[i] > '9' {
			return nil
		}
	}
	prefix, err := strconv.Atoi(prefixText)
	if err != nil || prefix > len(bytes)*8 {
		return nil
	}
	return &Cidr{Bytes: bytes, Prefix: prefix}
}

// IPInCidr reports whether ip is contained in cidr.
func IPInCidr(ip IPBytes, cidr *Cidr) bool {
	if cidr == nil || len(ip) != len(cidr.Bytes) {
		return false
	}
	bits := cidr.Prefix
	for i := 0; bits > 0; i++ {
		take := 8
		if bits < 8 {
			take = bits
		}
		mask := byte(0xff)
		if take != 8 {
			mask = byte(0xff << (8 - take))
		}
		if ip[i]&mask != cidr.Bytes[i]&mask {
			return false
		}
		bits -= take
	}
	return true
}

// FormatIP renders an IP in canonical form (RFC 5952 for IPv6).
func FormatIP(bytes IPBytes) string {
	if len(bytes) == 4 {
		return fmt.Sprintf("%d.%d.%d.%d", bytes[0], bytes[1], bytes[2], bytes[3])
	}
	if len(bytes) != 16 {
		return ""
	}
	groups := make([]int, 8)
	for i := 0; i < 8; i++ {
		groups[i] = int(bytes[i*2])<<8 | int(bytes[i*2+1])
	}
	bestStart := -1
	bestLength := 1
	for i := 0; i < 8; {
		if groups[i] != 0 {
			i++
			continue
		}
		j := i
		for j < 8 && groups[j] == 0 {
			j++
		}
		if j-i > bestLength {
			bestStart = i
			bestLength = j - i
		}
		i = j
	}
	hex := make([]string, 8)
	for i, g := range groups {
		hex[i] = strconv.FormatInt(int64(g), 16)
	}
	if bestStart < 0 {
		return strings.Join(hex, ":")
	}
	head := strings.Join(hex[:bestStart], ":")
	tail := strings.Join(hex[bestStart+bestLength:], ":")
	return head + "::" + tail
}

// FormatCidr renders a CIDR in canonical form.
func FormatCidr(cidr *Cidr) string {
	if cidr == nil {
		return ""
	}
	return fmt.Sprintf("%s/%d", FormatIP(cidr.Bytes), cidr.Prefix)
}

var durationUnits = map[string]float64{
	"ms": 1,
	"s":  1000,
	"m":  60_000,
	"h":  3_600_000,
	"d":  86_400_000,
}

// ParseDuration parses a duration such as 500ms, 30s, 5m, 1h, or 1d into
// milliseconds.
func ParseDuration(input string) (float64, bool) {
	var suffix string
	var unit float64
	for _, candidate := range []string{"ms", "s", "m", "h", "d"} {
		if strings.HasSuffix(input, candidate) {
			suffix = candidate
			unit = durationUnits[candidate]
			break
		}
	}
	if suffix == "" {
		return 0, false
	}
	digits := input[:len(input)-len(suffix)]
	if digits == "" {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	value := float64(n) * unit
	if math.IsInf(value, 0) || math.IsNaN(value) || math.Trunc(value) != value || value > maxSafeInteger {
		return 0, false
	}
	return value, true
}

// FormatDuration renders milliseconds using the largest exact unit.
func FormatDuration(ms float64) string {
	for _, unit := range []string{"d", "h", "m", "s"} {
		size := durationUnits[unit]
		if ms >= size && math.Mod(ms, size) == 0 {
			return strconv.FormatFloat(ms/size, 'f', -1, 64) + unit
		}
	}
	return strconv.FormatFloat(ms, 'f', -1, 64) + "ms"
}
