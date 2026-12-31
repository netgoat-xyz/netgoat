package challenge

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"strconv"
	"sync"
	"time"
)

type ChallengeType string

const (
	ChallengeNone        ChallengeType = "none"
	ChallengeProofOfWork ChallengeType = "pow"
)

const (
	nonceBytes             = 16
	defaultMaxChallenges   = 4096
	defaultMaxVerified     = 4096
	defaultMaxFailures     = 5
	defaultChallengeTTL    = 90 * time.Second
	defaultVerificationTTL = 2 * time.Minute
	defaultBaseDifficulty  = 16
	defaultMaxDifficulty   = 22
	defaultMismatchBump    = 2
	defaultLoadStep        = 128
	maxBindingBytes        = 4096
	maxCounterBytes        = 20
)

// Challenge is the complete public proof-of-work wire value. MAC is the
// HMAC-SHA256 commitment and Counter is submitted separately by the solver.
type Challenge struct {
	Type       ChallengeType `json:"-"`
	Nonce      string        `json:"nonce"`
	Difficulty int           `json:"difficulty"`
	Expires    int64         `json:"expires"`
	MAC        string        `json:"mac"`
}

// Options bounds the store and calibrates work. Zero values use secure,
// short-lived defaults. Secret should contain at least 32 random bytes when it
// is supplied; an ephemeral process secret is generated otherwise.
type Options struct {
	Now               func() time.Time
	Secret            []byte
	MaxChallenges     int
	MaxVerified       int
	MaxFailedAttempts int
	ChallengeTTL      time.Duration
	VerificationTTL   time.Duration
	BaseDifficulty    int
	MaxDifficulty     int
	MismatchBump      int
	LoadStep          int
}

type bindingKey [sha256.Size]byte

type challengeEntry struct {
	challenge      Challenge
	binding        bindingKey
	failedAttempts int
	order          *list.Element
}

type verifiedEntry struct {
	binding   bindingKey
	expiresAt time.Time
	order     *list.Element
}

type Store struct {
	mu sync.RWMutex

	secret         [sha256.Size]byte
	challenges     map[string]*challengeEntry
	challengeOrder list.List
	verified       map[bindingKey]*verifiedEntry
	verifiedOrder  list.List

	now               func() time.Time
	maxChallenges     int
	maxVerified       int
	maxFailedAttempts int
	challengeTTL      time.Duration
	verificationTTL   time.Duration
	baseDifficulty    int
	maxDifficulty     int
	mismatchBump      int
	loadStep          int
}

func NewStore(options ...Options) *Store {
	var config Options
	if len(options) > 0 {
		config = options[0]
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.MaxChallenges <= 0 {
		config.MaxChallenges = defaultMaxChallenges
	}
	if config.MaxVerified <= 0 {
		config.MaxVerified = defaultMaxVerified
	}
	if config.MaxFailedAttempts <= 0 {
		config.MaxFailedAttempts = defaultMaxFailures
	}
	if config.ChallengeTTL <= 0 {
		config.ChallengeTTL = defaultChallengeTTL
	}
	if config.VerificationTTL <= 0 {
		config.VerificationTTL = defaultVerificationTTL
	}
	if config.BaseDifficulty <= 0 {
		config.BaseDifficulty = defaultBaseDifficulty
	}
	if config.MaxDifficulty < config.BaseDifficulty {
		config.MaxDifficulty = defaultMaxDifficulty
		if config.MaxDifficulty < config.BaseDifficulty {
			config.MaxDifficulty = config.BaseDifficulty
		}
	}
	if config.MaxDifficulty > 30 {
		config.MaxDifficulty = 30
	}
	if config.MismatchBump <= 0 {
		config.MismatchBump = defaultMismatchBump
	}
	if config.LoadStep <= 0 {
		config.LoadStep = defaultLoadStep
	}

	store := &Store{
		challenges:        make(map[string]*challengeEntry),
		verified:          make(map[bindingKey]*verifiedEntry),
		now:               config.Now,
		maxChallenges:     config.MaxChallenges,
		maxVerified:       config.MaxVerified,
		maxFailedAttempts: config.MaxFailedAttempts,
		challengeTTL:      config.ChallengeTTL,
		verificationTTL:   config.VerificationTTL,
		baseDifficulty:    config.BaseDifficulty,
		maxDifficulty:     config.MaxDifficulty,
		mismatchBump:      config.MismatchBump,
		loadStep:          config.LoadStep,
	}
	if len(config.Secret) > 0 {
		store.secret = sha256.Sum256(config.Secret)
	} else if _, err := rand.Read(store.secret[:]); err != nil {
		panic("challenge: secure randomness unavailable: " + err.Error())
	}
	return store
}

// Create issues a proof bound to one terminated TLS session. BrowserMismatch
// is independent of User-Agent category; it only applies when observed stack
// data contradicts a browser claim.
func (s *Store) Create(sessionBinding string, browserMismatch bool) *Challenge {
	if s == nil || sessionBinding == "" || len(sessionBinding) > maxBindingBytes {
		return nil
	}

	var nonce [nonceBytes]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		panic("challenge: secure randomness unavailable: " + err.Error())
	}
	nonceString := base64.RawURLEncoding.EncodeToString(nonce[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.cleanupExpiredLocked(now)
	for len(s.challenges) >= s.maxChallenges {
		s.removeOldestChallengeLocked()
	}
	for {
		if _, exists := s.challenges[nonceString]; !exists {
			break
		}
		if _, err := rand.Read(nonce[:]); err != nil {
			panic("challenge: secure randomness unavailable: " + err.Error())
		}
		nonceString = base64.RawURLEncoding.EncodeToString(nonce[:])
	}

	difficulty := s.difficultyLocked(browserMismatch)
	expires := now.Add(s.challengeTTL).Unix()
	mac := s.commitment(sessionBinding, nonceString, difficulty, expires)
	challenge := Challenge{
		Type:       ChallengeProofOfWork,
		Nonce:      nonceString,
		Difficulty: difficulty,
		Expires:    expires,
		MAC:        base64.RawURLEncoding.EncodeToString(mac[:]),
	}
	entry := &challengeEntry{challenge: challenge, binding: makeBindingKey(sessionBinding)}
	entry.order = s.challengeOrder.PushBack(entry)
	s.challenges[nonceString] = entry
	clone := challenge
	return &clone
}

func (s *Store) difficultyLocked(browserMismatch bool) int {
	difficulty := s.baseDifficulty + len(s.challenges)/s.loadStep
	if browserMismatch {
		difficulty += s.mismatchBump
	}
	if difficulty > s.maxDifficulty {
		difficulty = s.maxDifficulty
	}
	return difficulty
}

// Verify checks one decimal uint64 counter. The work hash is
// SHA256(base64url_decode(mac) || uint64_be(counter)). Successful nonces are
// single-use and mark only this session binding as paid.
func (s *Store) Verify(nonce, counter, sessionBinding string) bool {
	if s == nil || len(nonce) != base64.RawURLEncoding.EncodedLen(nonceBytes) || len(counter) == 0 || len(counter) > maxCounterBytes || sessionBinding == "" || len(sessionBinding) > maxBindingBytes {
		return false
	}
	counterValue, err := strconv.ParseUint(counter, 10, 64)
	if err != nil {
		return false
	}
	binding := makeBindingKey(sessionBinding)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.cleanupExpiredLocked(now)
	entry, ok := s.challenges[nonce]
	if !ok || entry.binding != binding || now.Unix() >= entry.challenge.Expires {
		return false
	}
	expectedMAC := s.commitment(sessionBinding, entry.challenge.Nonce, entry.challenge.Difficulty, entry.challenge.Expires)
	providedMAC, err := base64.RawURLEncoding.DecodeString(entry.challenge.MAC)
	if err != nil || len(providedMAC) != sha256.Size || subtle.ConstantTimeCompare(providedMAC, expectedMAC[:]) != 1 {
		s.recordFailureLocked(entry)
		return false
	}
	if !validWork(expectedMAC[:], counterValue, entry.challenge.Difficulty) {
		s.recordFailureLocked(entry)
		return false
	}

	s.removeChallengeLocked(entry)
	s.markVerifiedLocked(binding, now)
	return true
}

func validWork(commitment []byte, counter uint64, difficulty int) bool {
	if len(commitment) != sha256.Size || difficulty < 0 || difficulty > sha256.Size*8 {
		return false
	}
	var input [sha256.Size + 8]byte
	copy(input[:sha256.Size], commitment)
	binary.BigEndian.PutUint64(input[sha256.Size:], counter)
	sum := sha256.Sum256(input[:])
	wholeBytes := difficulty / 8
	for index := 0; index < wholeBytes; index++ {
		if sum[index] != 0 {
			return false
		}
	}
	remaining := difficulty % 8
	return remaining == 0 || sum[wholeBytes]>>(8-remaining) == 0
}

func (s *Store) commitment(sessionBinding, nonce string, difficulty int, expires int64) [sha256.Size]byte {
	mac := hmac.New(sha256.New, s.secret[:])
	_, _ = mac.Write([]byte(sessionBinding))
	_, _ = mac.Write([]byte(nonce))
	_, _ = mac.Write([]byte{byte(difficulty)})
	var encodedExpiry [8]byte
	binary.BigEndian.PutUint64(encodedExpiry[:], uint64(expires))
	_, _ = mac.Write(encodedExpiry[:])
	var commitment [sha256.Size]byte
	copy(commitment[:], mac.Sum(nil))
	return commitment
}

func (s *Store) IsVerified(sessionBinding string) bool {
	if s == nil || sessionBinding == "" || len(sessionBinding) > maxBindingBytes {
		return false
	}
	binding := makeBindingKey(sessionBinding)
	s.mu.RLock()
	now := s.now()
	entry, ok := s.verified[binding]
	if ok && now.Before(entry.expiresAt) {
		s.mu.RUnlock()
		return true
	}
	s.mu.RUnlock()
	if !ok {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupExpiredLocked(now)
	entry, ok = s.verified[binding]
	return ok && now.Before(entry.expiresAt)
}

func (s *Store) recordFailureLocked(entry *challengeEntry) {
	entry.failedAttempts++
	if entry.failedAttempts >= s.maxFailedAttempts {
		s.removeChallengeLocked(entry)
	}
}

func (s *Store) markVerifiedLocked(binding bindingKey, now time.Time) {
	expiresAt := now.Add(s.verificationTTL)
	if entry, ok := s.verified[binding]; ok {
		entry.expiresAt = expiresAt
		s.verifiedOrder.MoveToBack(entry.order)
		return
	}
	for len(s.verified) >= s.maxVerified {
		s.removeOldestVerifiedLocked()
	}
	entry := &verifiedEntry{binding: binding, expiresAt: expiresAt}
	entry.order = s.verifiedOrder.PushBack(entry)
	s.verified[binding] = entry
}

func (s *Store) cleanupExpiredLocked(now time.Time) {
	for {
		oldest := s.challengeOrder.Front()
		if oldest == nil {
			break
		}
		entry := oldest.Value.(*challengeEntry)
		if now.Unix() < entry.challenge.Expires {
			break
		}
		s.removeChallengeLocked(entry)
	}
	for {
		oldest := s.verifiedOrder.Front()
		if oldest == nil {
			break
		}
		entry := oldest.Value.(*verifiedEntry)
		if now.Before(entry.expiresAt) {
			break
		}
		s.removeVerifiedLocked(entry)
	}
}

func (s *Store) removeOldestChallengeLocked() {
	if oldest := s.challengeOrder.Front(); oldest != nil {
		s.removeChallengeLocked(oldest.Value.(*challengeEntry))
	}
}

func (s *Store) removeChallengeLocked(entry *challengeEntry) {
	current, ok := s.challenges[entry.challenge.Nonce]
	if !ok || current != entry {
		return
	}
	delete(s.challenges, entry.challenge.Nonce)
	if entry.order != nil {
		s.challengeOrder.Remove(entry.order)
		entry.order = nil
	}
}

func (s *Store) removeOldestVerifiedLocked() {
	if oldest := s.verifiedOrder.Front(); oldest != nil {
		s.removeVerifiedLocked(oldest.Value.(*verifiedEntry))
	}
}

func (s *Store) removeVerifiedLocked(entry *verifiedEntry) {
	current, ok := s.verified[entry.binding]
	if !ok || current != entry {
		return
	}
	delete(s.verified, entry.binding)
	if entry.order != nil {
		s.verifiedOrder.Remove(entry.order)
		entry.order = nil
	}
}

func makeBindingKey(binding string) bindingKey { return sha256.Sum256([]byte(binding)) }
