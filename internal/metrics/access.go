package metrics

import (
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

const metricsTokenHeader = "X-NetGoat-Metrics-Token"

// AccessControl gates the metrics endpoints. A bearer token permits access from
// any source; without a token, scrapes are limited to explicit CIDRs and
// default to loopback only.
type AccessControl struct {
	token  string
	public bool
	nets   []netip.Prefix
}

// NewAccessControl validates the metrics allowlist. An empty allowlist means
// loopback only. Public access is allowed only as an explicit opt-in.
func NewAccessControl(allowedCIDRs []string, token string, public bool) (*AccessControl, error) {
	control := &AccessControl{
		token:  strings.TrimSpace(token),
		public: public,
		nets:   make([]netip.Prefix, 0, len(allowedCIDRs)),
	}
	if len(allowedCIDRs) == 0 {
		allowedCIDRs = []string{"127.0.0.1/32", "::1/128"}
	}
	for _, raw := range allowedCIDRs {
		value := strings.TrimSpace(raw)
		if value == "" {
			return nil, fmt.Errorf("metrics allowed CIDR cannot be empty")
		}
		if strings.Contains(value, "/") {
			prefix, err := netip.ParsePrefix(value)
			if err != nil || prefix.Addr().Zone() != "" {
				return nil, fmt.Errorf("invalid metrics allowed CIDR %q", raw)
			}
			if prefix.Addr().Is4In6() {
				if prefix.Bits() < 96 {
					return nil, fmt.Errorf("invalid IPv4-mapped metrics CIDR %q", raw)
				}
				prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
			}
			control.nets = append(control.nets, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(value)
		if err != nil || addr.Zone() != "" {
			return nil, fmt.Errorf("invalid metrics allowed address %q", raw)
		}
		addr = addr.Unmap()
		control.nets = append(control.nets, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return control, nil
}

// Allow reports whether the request may read metrics. The direct socket peer
// is used deliberately; forwarding headers are never trusted for this check.
func (a *AccessControl) Allow(r *http.Request) bool {
	if a == nil || r == nil {
		return false
	}
	if a.token != "" {
		supplied := strings.TrimSpace(r.Header.Get("Authorization"))
		if len(supplied) >= 7 && strings.EqualFold(supplied[:7], "Bearer ") {
			supplied = strings.TrimSpace(supplied[7:])
		} else {
			supplied = strings.TrimSpace(r.Header.Get(metricsTokenHeader))
		}
		if subtle.ConstantTimeCompare([]byte(supplied), []byte(a.token)) == 1 {
			return true
		}
	}
	if a.public {
		return true
	}
	addr, ok := remoteAddress(r.RemoteAddr)
	if !ok {
		return false
	}
	for _, prefix := range a.nets {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func remoteAddress(raw string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(strings.TrimSpace(raw))
	if err != nil {
		host = strings.TrimSpace(raw)
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
