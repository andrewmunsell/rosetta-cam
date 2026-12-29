package onvif

import (
	"crypto/md5" // Legacy HTTP Digest algorithm implemented by ONVIF clients.
	"crypto/rand"
	"crypto/sha1" // Required by WS-Security UsernameToken PasswordDigest.
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	realm     = "Rosetta Cam"
	maxNonces = 2048
	clockSkew = 5 * time.Minute
)

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type usernameToken struct {
	Username string
	Password struct {
		Type   string `xml:"Type,attr"`
		Digest string `xml:",chardata"`
	}
	Nonce   string
	Created string
}

// Separate per-camera stores. A valid HTTP challenge may be reused with new
// nonce counts. A UsernameToken nonce must never be accepted twice.
type authState struct {
	mu         sync.Mutex
	challenges map[string]*challenge
	tokens     map[string]time.Time
}
type challenge struct {
	expires time.Time
	counts  map[string]uint64
}

func (h *Handler) unauthorized(w http.ResponseWriter) {
	nonce := randomID()
	h.auth.mu.Lock()
	now := time.Now()
	for key, c := range h.auth.challenges {
		if !now.Before(c.expires) {
			delete(h.auth.challenges, key)
		}
	}
	if len(h.auth.challenges) >= maxNonces {
		// Bound memory while still allowing a fresh client to authenticate.
		for key := range h.auth.challenges {
			delete(h.auth.challenges, key)
			break
		}
	}
	h.auth.challenges[nonce] = &challenge{expires: now.Add(clockSkew), counts: make(map[string]uint64)}
	h.auth.mu.Unlock()
	w.Header().Set("WWW-Authenticate", `Digest realm="`+realm+`", nonce="`+nonce+`", algorithm=MD5, qop="auth"`)
	w.WriteHeader(http.StatusUnauthorized)
}

// digestFields parses the comma-separated authentication parameters, respecting
// escaped quotes and commas inside quoted strings. Reject duplicate parameters.
func digestFields(header string) map[string]string {
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Digest") {
		return nil
	}
	fields := map[string]string{}
	for rest != "" {
		key, raw, ok := strings.Cut(rest, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if _, dup := fields[key]; !ok || dup || key == "" {
			return nil
		}
		raw = strings.TrimSpace(raw)
		if strings.HasPrefix(raw, `"`) {
			var value strings.Builder
			i := 1
			for i < len(raw) && raw[i] != '"' {
				if raw[i] == '\\' {
					i++
					if i == len(raw) {
						return nil
					}
				}
				value.WriteByte(raw[i])
				i++
			}
			if i == len(raw) {
				return nil
			}
			fields[key] = value.String()
			rest = strings.TrimSpace(raw[i+1:])
			if rest != "" {
				if rest[0] != ',' {
					return nil
				}
				rest = rest[1:]
			}
		} else {
			value, tail, _ := strings.Cut(raw, ",")
			fields[key] = strings.TrimSpace(value)
			rest = tail
		}
	}
	return fields
}

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (h *Handler) digest(r *http.Request) bool {
	f := digestFields(r.Header.Get("Authorization"))
	if f == nil || f["realm"] != realm || f["username"] != h.cfg.Username || f["qop"] != "auth" || f["uri"] != r.URL.RequestURI() {
		return false
	}
	if alg := f["algorithm"]; alg != "" && !strings.EqualFold(alg, "MD5") {
		return false
	}
	count, err := strconv.ParseUint(f["nc"], 16, 32)
	client := f["cnonce"]
	if err != nil || count == 0 || len(f["nc"]) != 8 || len(client) == 0 || len(client) > 256 {
		return false
	}
	a1 := md5hex(h.cfg.Username + ":" + realm + ":" + h.cfg.Password)
	a2 := md5hex(r.Method + ":" + f["uri"])
	expected := md5hex(strings.Join([]string{a1, f["nonce"], f["nc"], client, "auth", a2}, ":"))
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(f["response"])), []byte(expected)) != 1 {
		return false
	}
	h.auth.mu.Lock()
	defer h.auth.mu.Unlock()
	c := h.auth.challenges[f["nonce"]]
	if c == nil || !time.Now().Before(c.expires) || count <= c.counts[client] {
		return false
	}
	if c.counts[client] == 0 && len(c.counts) >= 128 {
		return false
	}
	c.counts[client] = count
	return true
}

func (h *Handler) token(t usernameToken) bool {
	if t.Username != h.cfg.Username || !strings.HasSuffix(t.Password.Type, "#PasswordDigest") {
		return false
	}
	created, err := time.Parse(time.RFC3339Nano, t.Created)
	now := time.Now()
	if err != nil || !created.After(now.Add(-clockSkew)) || created.After(now.Add(clockSkew)) {
		return false
	}
	nonce, err := base64.StdEncoding.DecodeString(strings.TrimSpace(t.Nonce))
	if err != nil || len(nonce) == 0 || len(nonce) > 256 {
		return false
	}
	expected := sha1.Sum(append(nonce, []byte(t.Created+h.cfg.Password)...))
	supplied, err := base64.StdEncoding.DecodeString(strings.TrimSpace(t.Password.Digest))
	if err != nil || subtle.ConstantTimeCompare(expected[:], supplied) != 1 {
		return false
	}
	key := string(nonce)
	h.auth.mu.Lock()
	defer h.auth.mu.Unlock()
	for s, until := range h.auth.tokens {
		if !now.Before(until) {
			delete(h.auth.tokens, s)
		}
	}
	if _, used := h.auth.tokens[key]; used || len(h.auth.tokens) >= maxNonces {
		return false
	}
	h.auth.tokens[key] = created.Add(clockSkew)
	return true
}
