package challenge

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxSignatureHeaderBytes    = 16 << 10
	maxDirectoryBytes          = 256 << 10
	defaultDirectoryTTL        = 5 * time.Minute
	defaultSignatureWindow     = 5 * time.Minute
	defaultSignatureSkew       = 30 * time.Second
	defaultDirectoryTimeout    = 5 * time.Second
	maxAcceptedSignatureNonces = 8192
	maxSignatureNonceBytes     = 512
)

type WebBotAuthConfig struct {
	PinnedDirectories    []string
	HTTPClient           *http.Client
	CacheTTL             time.Duration
	MaxSignatureLifetime time.Duration
	ClockSkew            time.Duration
	Now                  func() time.Time
}

type directoryCacheEntry struct {
	keys      map[string]ed25519.PublicKey
	expiresAt time.Time
}

type directoryFetch struct {
	done chan struct{}
	keys map[string]ed25519.PublicKey
	err  error
}

// WebBotAuthVerifier verifies only Ed25519 RFC 9421 signatures whose
// Signature-Agent directory was explicitly pinned by the operator.
type WebBotAuthVerifier struct {
	mu sync.RWMutex

	pinned      map[string]struct{}
	cache       map[string]directoryCacheEntry
	fetches     map[string]*directoryFetch
	usedNonces  map[string]time.Time
	client      *http.Client
	cacheTTL    time.Duration
	maxLifetime time.Duration
	clockSkew   time.Duration
	now         func() time.Time
}

func NewWebBotAuthVerifier(config WebBotAuthConfig) (*WebBotAuthVerifier, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.CacheTTL <= 0 {
		config.CacheTTL = defaultDirectoryTTL
	}
	if config.MaxSignatureLifetime <= 0 {
		config.MaxSignatureLifetime = defaultSignatureWindow
	}
	if config.ClockSkew <= 0 {
		config.ClockSkew = defaultSignatureSkew
	}
	client := &http.Client{Timeout: defaultDirectoryTimeout}
	if config.HTTPClient != nil {
		clone := *config.HTTPClient
		client = &clone
		if client.Timeout <= 0 {
			client.Timeout = defaultDirectoryTimeout
		}
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return errors.New("web bot auth directory redirects are disabled")
	}

	verifier := &WebBotAuthVerifier{
		pinned:      make(map[string]struct{}, len(config.PinnedDirectories)),
		cache:       make(map[string]directoryCacheEntry),
		fetches:     make(map[string]*directoryFetch),
		usedNonces:  make(map[string]time.Time),
		client:      client,
		cacheTTL:    config.CacheTTL,
		maxLifetime: config.MaxSignatureLifetime,
		clockSkew:   config.ClockSkew,
		now:         config.Now,
	}
	for _, rawDirectory := range config.PinnedDirectories {
		directory := strings.TrimSpace(rawDirectory)
		parsed, err := url.Parse(directory)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
			return nil, fmt.Errorf("invalid pinned Web Bot Auth directory %q", rawDirectory)
		}
		verifier.pinned[directory] = struct{}{}
	}
	return verifier, nil
}

// VerifyRequest returns false for missing, unknown, malformed, expired, or
// unverifiable signatures. Callers then continue to the proof-of-work lane.
func (v *WebBotAuthVerifier) VerifyRequest(ctx context.Context, request *http.Request) bool {
	if v == nil || request == nil || len(v.pinned) == 0 {
		return false
	}
	signatureInput := strings.Join(request.Header.Values("Signature-Input"), ",")
	signatureHeader := strings.Join(request.Header.Values("Signature"), ",")
	signatureAgent := strings.Join(request.Header.Values("Signature-Agent"), ",")
	if signatureInput == "" || signatureHeader == "" || signatureAgent == "" || len(signatureInput) > maxSignatureHeaderBytes || len(signatureHeader) > maxSignatureHeaderBytes || len(signatureAgent) > maxSignatureHeaderBytes {
		return false
	}

	inputs, err := parseSignatureInputs(signatureInput)
	if err != nil {
		return false
	}
	signatures, err := parseSignatures(signatureHeader)
	if err != nil {
		return false
	}
	agents, legacyAgent, err := parseSignatureAgents(signatureAgent)
	if err != nil {
		return false
	}

	for _, input := range inputs {
		signature, ok := signatures[input.label]
		if !ok || !v.validSignatureParameters(input) {
			continue
		}
		directory, signingBase, ok := signatureBase(request, input, agents, legacyAgent)
		if !ok {
			continue
		}
		if _, pinned := v.pinned[directory]; !pinned {
			continue
		}
		keys, err := v.directoryKeys(ctx, directory)
		if err != nil {
			continue
		}
		publicKey, ok := keys[input.keyID]
		if ok && ed25519.Verify(publicKey, []byte(signingBase), signature) && v.acceptNonce(directory, input.keyID, input.nonce, input.expires) {
			return true
		}
	}
	return false
}

type signatureInputValue struct {
	label      string
	components []signatureComponent
	serialized string
	created    int64
	expires    int64
	keyID      string
	algorithm  string
	tag        string
	nonce      string
}

type signatureComponent struct {
	identifier string
	serialized string
	parameters map[string]string
}

func (v *WebBotAuthVerifier) validSignatureParameters(input signatureInputValue) bool {
	if input.tag != "web-bot-auth" || input.algorithm != "ed25519" || input.keyID == "" || input.nonce == "" || len(input.nonce) > maxSignatureNonceBytes || input.created <= 0 || input.expires <= input.created {
		return false
	}
	now := v.now()
	created := time.Unix(input.created, 0)
	expires := time.Unix(input.expires, 0)
	if created.After(now.Add(v.clockSkew)) || !expires.After(now) {
		return false
	}
	if expires.Sub(created) > v.maxLifetime || created.Before(now.Add(-v.maxLifetime-v.clockSkew)) {
		return false
	}
	return true
}

func signatureBase(request *http.Request, input signatureInputValue, agents map[string]string, legacyAgent string) (string, string, bool) {
	var base strings.Builder
	directory := ""
	hasAuthority := false
	hasSignatureAgent := false
	for _, component := range input.components {
		value := ""
		switch component.identifier {
		case "@authority":
			if len(component.parameters) != 0 || request.Host == "" {
				return "", "", false
			}
			value = request.Host
			hasAuthority = true
		case "@method":
			value = request.Method
		case "@path":
			value = request.URL.EscapedPath()
			if value == "" {
				value = "/"
			}
		case "@query":
			value = "?" + request.URL.RawQuery
		case "@scheme":
			value = request.URL.Scheme
			if value == "" && request.TLS != nil {
				value = "https"
			}
		case "@target-uri":
			value = request.URL.String()
		case "signature-agent":
			key := component.parameters["key"]
			if key != "" {
				directory = agents[key]
			} else {
				directory = legacyAgent
			}
			if directory == "" {
				return "", "", false
			}
			value = quoteStructuredString(directory)
			hasSignatureAgent = true
		default:
			if strings.HasPrefix(component.identifier, "@") || len(component.parameters) != 0 {
				return "", "", false
			}
			values := request.Header.Values(component.identifier)
			if len(values) == 0 {
				return "", "", false
			}
			for index := range values {
				values[index] = strings.TrimSpace(values[index])
			}
			value = strings.Join(values, ", ")
		}
		fmt.Fprintf(&base, "%s: %s\n", component.serialized, value)
	}
	if !hasAuthority || !hasSignatureAgent || directory == "" {
		return "", "", false
	}
	fmt.Fprintf(&base, "%q: %s", "@signature-params", input.serialized)
	return directory, base.String(), true
}

func parseSignatureInputs(header string) ([]signatureInputValue, error) {
	members, err := splitTopLevel(header, ',')
	if err != nil {
		return nil, err
	}
	inputs := make([]signatureInputValue, 0, len(members))
	seenLabels := make(map[string]struct{}, len(members))
	for _, member := range members {
		label, value, ok := cutMember(member)
		if !ok || !strings.HasPrefix(value, "(") {
			return nil, errors.New("invalid Signature-Input member")
		}
		if _, duplicate := seenLabels[label]; duplicate {
			return nil, errors.New("duplicate Signature-Input label")
		}
		seenLabels[label] = struct{}{}
		closeIndex, err := matchingParen(value)
		if err != nil {
			return nil, err
		}
		components, err := parseComponents(value[1:closeIndex])
		if err != nil || len(components) == 0 {
			return nil, errors.New("invalid Signature-Input components")
		}
		parameters, err := parseParameters(value[closeIndex+1:])
		if err != nil {
			return nil, err
		}
		created, errCreated := strconv.ParseInt(parameters["created"], 10, 64)
		expires, errExpires := strconv.ParseInt(parameters["expires"], 10, 64)
		if errCreated != nil || errExpires != nil {
			return nil, errors.New("invalid Signature-Input timestamps")
		}
		inputs = append(inputs, signatureInputValue{
			label: label, components: components, serialized: strings.TrimSpace(value),
			created: created, expires: expires, keyID: parameters["keyid"], algorithm: parameters["alg"], tag: parameters["tag"],
			nonce: parameters["nonce"],
		})
	}
	return inputs, nil
}

func parseComponents(value string) ([]signatureComponent, error) {
	components := make([]signatureComponent, 0, 4)
	for offset := 0; ; {
		for offset < len(value) && (value[offset] == ' ' || value[offset] == '\t') {
			offset++
		}
		if offset == len(value) {
			return components, nil
		}
		if value[offset] != '"' {
			return nil, errors.New("component identifier is not a string")
		}
		end, decoded, err := parseQuoted(value, offset)
		if err != nil {
			return nil, err
		}
		identifier := strings.ToLower(decoded)
		serializedEnd := end
		for serializedEnd < len(value) && value[serializedEnd] == ';' {
			serializedEnd++
			for serializedEnd < len(value) && isTokenByte(value[serializedEnd]) {
				serializedEnd++
			}
			if serializedEnd < len(value) && value[serializedEnd] == '=' {
				serializedEnd++
				if serializedEnd < len(value) && value[serializedEnd] == '"' {
					quotedEnd, _, err := parseQuoted(value, serializedEnd)
					if err != nil {
						return nil, err
					}
					serializedEnd = quotedEnd
				} else {
					for serializedEnd < len(value) && isBareItemByte(value[serializedEnd]) {
						serializedEnd++
					}
				}
			}
		}
		serialized := value[offset:serializedEnd]
		parameterStart := strings.IndexByte(serialized, ';')
		parameters := map[string]string{}
		if parameterStart >= 0 {
			parameters, err = parseParameters(serialized[parameterStart:])
			if err != nil {
				return nil, err
			}
		}
		components = append(components, signatureComponent{identifier: identifier, serialized: serialized, parameters: parameters})
		offset = serializedEnd
	}
}

func parseSignatures(header string) (map[string][]byte, error) {
	members, err := splitTopLevel(header, ',')
	if err != nil {
		return nil, err
	}
	result := make(map[string][]byte, len(members))
	for _, member := range members {
		label, value, ok := cutMember(member)
		if !ok || len(value) < 2 || value[0] != ':' || value[len(value)-1] != ':' {
			return nil, errors.New("invalid Signature member")
		}
		signature, err := base64.StdEncoding.DecodeString(value[1 : len(value)-1])
		if err != nil {
			return nil, err
		}
		if _, duplicate := result[label]; duplicate {
			return nil, errors.New("duplicate Signature label")
		}
		result[label] = signature
	}
	return result, nil
}

func parseSignatureAgents(header string) (map[string]string, string, error) {
	header = strings.TrimSpace(header)
	if strings.HasPrefix(header, "\"") {
		end, value, err := parseQuoted(header, 0)
		if err != nil || strings.TrimSpace(header[end:]) != "" {
			return nil, "", errors.New("invalid legacy Signature-Agent")
		}
		return nil, value, nil
	}
	members, err := splitTopLevel(header, ',')
	if err != nil {
		return nil, "", err
	}
	agents := make(map[string]string, len(members))
	for _, member := range members {
		key, value, ok := cutMember(member)
		if !ok || !strings.HasPrefix(value, "\"") {
			return nil, "", errors.New("invalid Signature-Agent dictionary")
		}
		end, decoded, err := parseQuoted(value, 0)
		if err != nil || strings.TrimSpace(value[end:]) != "" {
			return nil, "", errors.New("invalid Signature-Agent value")
		}
		if _, duplicate := agents[key]; duplicate {
			return nil, "", errors.New("duplicate Signature-Agent key")
		}
		agents[key] = decoded
	}
	return agents, "", nil
}

func parseParameters(value string) (map[string]string, error) {
	parameters := make(map[string]string)
	for offset := 0; offset < len(value); {
		for offset < len(value) && (value[offset] == ' ' || value[offset] == '\t') {
			offset++
		}
		if offset == len(value) {
			break
		}
		if value[offset] != ';' {
			return nil, errors.New("invalid structured parameter")
		}
		offset++
		start := offset
		for offset < len(value) && isTokenByte(value[offset]) {
			offset++
		}
		if start == offset {
			return nil, errors.New("empty structured parameter")
		}
		name := strings.ToLower(value[start:offset])
		parameterValue := "?1"
		if offset < len(value) && value[offset] == '=' {
			offset++
			if offset < len(value) && value[offset] == '"' {
				end, decoded, err := parseQuoted(value, offset)
				if err != nil {
					return nil, err
				}
				parameterValue = decoded
				offset = end
			} else {
				start = offset
				for offset < len(value) && isBareItemByte(value[offset]) {
					offset++
				}
				if start == offset {
					return nil, errors.New("empty structured parameter value")
				}
				parameterValue = value[start:offset]
			}
		}
		if _, duplicate := parameters[name]; duplicate {
			return nil, errors.New("duplicate structured parameter")
		}
		parameters[name] = parameterValue
	}
	return parameters, nil
}

func parseQuoted(value string, start int) (int, string, error) {
	if start >= len(value) || value[start] != '"' {
		return start, "", errors.New("expected structured string")
	}
	var decoded strings.Builder
	for offset := start + 1; offset < len(value); offset++ {
		switch value[offset] {
		case '"':
			return offset + 1, decoded.String(), nil
		case '\\':
			offset++
			if offset >= len(value) || value[offset] != '\\' && value[offset] != '"' {
				return start, "", errors.New("invalid structured string escape")
			}
			decoded.WriteByte(value[offset])
		default:
			if value[offset] < 0x20 || value[offset] > 0x7e {
				return start, "", errors.New("invalid structured string byte")
			}
			decoded.WriteByte(value[offset])
		}
	}
	return start, "", errors.New("unterminated structured string")
}

func splitTopLevel(value string, separator byte) ([]string, error) {
	var members []string
	start, depth, quoted, escaped := 0, 0, false, false
	for index := 0; index < len(value); index++ {
		current := value[index]
		if quoted {
			if escaped {
				escaped = false
			} else if current == '\\' {
				escaped = true
			} else if current == '"' {
				quoted = false
			}
			continue
		}
		switch current {
		case '"':
			quoted = true
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return nil, errors.New("unbalanced structured field")
			}
		default:
			if current == separator && depth == 0 {
				members = append(members, strings.TrimSpace(value[start:index]))
				start = index + 1
			}
		}
	}
	if quoted || depth != 0 || escaped {
		return nil, errors.New("unterminated structured field")
	}
	members = append(members, strings.TrimSpace(value[start:]))
	for _, member := range members {
		if member == "" {
			return nil, errors.New("empty structured dictionary member")
		}
	}
	return members, nil
}

func cutMember(member string) (string, string, bool) {
	index := strings.IndexByte(member, '=')
	if index <= 0 {
		return "", "", false
	}
	label := strings.TrimSpace(member[:index])
	if label == "" {
		return "", "", false
	}
	for index := range label {
		if !isTokenByte(label[index]) {
			return "", "", false
		}
	}
	return label, strings.TrimSpace(member[index+1:]), true
}

func matchingParen(value string) (int, error) {
	quoted, escaped := false, false
	for index := 1; index < len(value); index++ {
		if quoted {
			if escaped {
				escaped = false
			} else if value[index] == '\\' {
				escaped = true
			} else if value[index] == '"' {
				quoted = false
			}
			continue
		}
		if value[index] == '"' {
			quoted = true
		} else if value[index] == ')' {
			return index, nil
		}
	}
	return 0, errors.New("unterminated Signature-Input inner list")
}

func isTokenByte(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' || strings.ContainsRune("_-.*/", rune(value))
}

func isBareItemByte(value byte) bool {
	return isTokenByte(value) || value == ':' || value == '?' || value == '+'
}

func quoteStructuredString(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

func (v *WebBotAuthVerifier) acceptNonce(directory, keyID, nonce string, expires int64) bool {
	now := v.now()
	key := directory + "\x00" + keyID + "\x00" + nonce
	v.mu.Lock()
	defer v.mu.Unlock()
	if previous, exists := v.usedNonces[key]; exists {
		if now.Before(previous) {
			return false
		}
		delete(v.usedNonces, key)
	}
	if len(v.usedNonces) >= maxAcceptedSignatureNonces {
		for candidate, expiry := range v.usedNonces {
			if !now.Before(expiry) {
				delete(v.usedNonces, candidate)
			}
		}
		if len(v.usedNonces) >= maxAcceptedSignatureNonces {
			return false
		}
	}
	v.usedNonces[key] = time.Unix(expires, 0)
	return true
}

type jwkSet struct {
	Keys []jwk `json:"keys"`
}

type jwk struct {
	KeyType   string `json:"kty"`
	Curve     string `json:"crv"`
	KeyID     string `json:"kid"`
	X         string `json:"x"`
	Use       string `json:"use"`
	Alg       string `json:"alg"`
	NotBefore int64  `json:"nbf"`
	Expires   int64  `json:"exp"`
}

func (v *WebBotAuthVerifier) directoryKeys(ctx context.Context, directory string) (map[string]ed25519.PublicKey, error) {
	now := v.now()
	v.mu.Lock()
	entry, ok := v.cache[directory]
	if ok && now.Before(entry.expiresAt) {
		v.mu.Unlock()
		return entry.keys, nil
	}
	if fetch, inFlight := v.fetches[directory]; inFlight {
		v.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-fetch.done:
			return fetch.keys, fetch.err
		}
	}
	fetch := &directoryFetch{done: make(chan struct{})}
	v.fetches[directory] = fetch
	v.mu.Unlock()

	keys, keyExpiry, err := v.fetchDirectory(ctx, directory, now)
	v.mu.Lock()
	if err == nil {
		cacheExpiry := v.now().Add(v.cacheTTL)
		if !keyExpiry.IsZero() && keyExpiry.Before(cacheExpiry) {
			cacheExpiry = keyExpiry
		}
		v.cache[directory] = directoryCacheEntry{keys: keys, expiresAt: cacheExpiry}
	}
	fetch.keys, fetch.err = keys, err
	delete(v.fetches, directory)
	close(fetch.done)
	v.mu.Unlock()
	return keys, err
}

func (v *WebBotAuthVerifier) fetchDirectory(ctx context.Context, directory string, now time.Time) (map[string]ed25519.PublicKey, time.Time, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, directory, nil)
	if err != nil {
		return nil, time.Time{}, err
	}
	request.Header.Set("Accept", "application/http-message-signatures-directory+json, application/json")
	response, err := v.client.Do(request)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, time.Time{}, fmt.Errorf("directory returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxDirectoryBytes+1))
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(body) > maxDirectoryBytes {
		return nil, time.Time{}, errors.New("directory response is too large")
	}
	var set jwkSet
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, time.Time{}, err
	}
	keys := make(map[string]ed25519.PublicKey, len(set.Keys))
	var earliestExpiry time.Time
	for _, candidate := range set.Keys {
		if candidate.KeyType != "OKP" || candidate.Curve != "Ed25519" || candidate.KeyID == "" || candidate.X == "" || candidate.Use != "" && candidate.Use != "sig" || candidate.Alg != "" && candidate.Alg != "EdDSA" && candidate.Alg != "ed25519" {
			continue
		}
		if candidate.NotBefore != 0 && now.Unix() < candidate.NotBefore || candidate.Expires != 0 && now.Unix() >= candidate.Expires {
			continue
		}
		decoded, err := base64.RawURLEncoding.DecodeString(candidate.X)
		if err != nil || len(decoded) != ed25519.PublicKeySize {
			continue
		}
		if _, duplicate := keys[candidate.KeyID]; duplicate {
			return nil, time.Time{}, fmt.Errorf("directory contains duplicate key id %q", candidate.KeyID)
		}
		keys[candidate.KeyID] = ed25519.PublicKey(append([]byte(nil), decoded...))
		if candidate.Expires != 0 {
			expiresAt := time.Unix(candidate.Expires, 0)
			if earliestExpiry.IsZero() || expiresAt.Before(earliestExpiry) {
				earliestExpiry = expiresAt
			}
		}
	}
	return keys, earliestExpiry, nil
}
