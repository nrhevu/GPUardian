package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	accessTokenPrefix                = "ga_"
	accessTokenSecretBytes           = 32
	accessTokenIDBytes               = 9
	accessTokenMaxNameBytes          = 80
	accessTokenMaxPerUser            = 32
	accessTokenMaxStored             = 128
	accessTokenMaxDays               = 365
	accessTokenLastUsedWriteInterval = 5 * time.Minute
	accessTokenInactiveRetention     = 90 * 24 * time.Hour
)

const (
	accessTokenScopeNodesRead           = "nodes:read"
	accessTokenScopeReservationsWrite   = "reservations:write"
	accessTokenScopeAuthorizationsWrite = "authorizations:write"
	accessTokenScopeResourcesRevoke     = "resources:revoke"
	accessTokenScopeKeysRead            = "keys:read"
	accessTokenScopeKeysReveal          = "keys:reveal"
	accessTokenScopeKeysRotate          = "keys:rotate"
	accessTokenScopeHistoryRead         = "history:read"
	accessTokenScopeHistoryWrite        = "history:write"
	accessTokenScopeLeasesRead          = "leases:read"
	accessTokenScopeLeasesWrite         = "leases:write"
)

// accessTokenMaxServiceDays bounds an expiry an admin sets on a service
// account's token. A service token may also have no expiry.
const accessTokenMaxServiceDays = 3650

// serviceTokenScopes are the only scopes a service account's token can carry.
// accessTokenSupportedScopes, which users pick from, excludes the lease scopes.
var serviceTokenScopes = map[string]struct{}{
	accessTokenScopeLeasesRead:  {},
	accessTokenScopeLeasesWrite: {},
	accessTokenScopeNodesRead:   {},
}

var accessTokenSupportedScopes = map[string]struct{}{
	accessTokenScopeNodesRead:           {},
	accessTokenScopeReservationsWrite:   {},
	accessTokenScopeAuthorizationsWrite: {},
	accessTokenScopeResourcesRevoke:     {},
	accessTokenScopeKeysRead:            {},
	accessTokenScopeKeysReveal:          {},
	accessTokenScopeKeysRotate:          {},
	accessTokenScopeHistoryRead:         {},
	accessTokenScopeHistoryWrite:        {},
}

var accessTokenDefaultScopes = []string{
	accessTokenScopeNodesRead,
	accessTokenScopeReservationsWrite,
	accessTokenScopeAuthorizationsWrite,
	accessTokenScopeResourcesRevoke,
	accessTokenScopeKeysRead,
	accessTokenScopeHistoryRead,
}

type AccessTokenRecord struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Hash       string     `json:"hash"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// PublicAccessToken.ExpiresAt is null for a service token with no expiry.
type PublicAccessToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

type CreatedAccessToken struct {
	PublicAccessToken
	Secret string `json:"secret"`
}

type AuthenticatedAccessToken struct {
	User   string
	Role   string
	ID     string
	Scopes []string
	// Suspended is set for a service account an admin turned off.
	Suspended bool
}

// tokenActive reports whether the token can authenticate at now. A zero
// ExpiresAt means no expiry, which only a service account's token can have.
func tokenActive(token AccessTokenRecord, now time.Time) bool {
	return token.RevokedAt == nil && (token.ExpiresAt.IsZero() || token.ExpiresAt.After(now))
}

func (s *UserStore) CreateAccessToken(username, name string, scopes []string, expiresAt time.Time) (CreatedAccessToken, error) {
	scopes, err := normalizeAccessTokenScopes(scopes)
	if err != nil {
		return CreatedAccessToken{}, err
	}
	now := time.Now().UTC()
	expiresAt = expiresAt.UTC()
	if !expiresAt.After(now) {
		return CreatedAccessToken{}, errors.New("token expiry must be in the future")
	}
	if expiresAt.After(now.Add(accessTokenMaxDays * 24 * time.Hour)) {
		return CreatedAccessToken{}, fmt.Errorf("token expiry must be within %d days", accessTokenMaxDays)
	}
	return s.createAccessToken(username, name, scopes, expiresAt, false)
}

// CreateServiceAccessToken mints a token for a service account. A zero
// expiresAt means the token never expires.
func (s *UserStore) CreateServiceAccessToken(username, name string, scopes []string, expiresAt time.Time) (CreatedAccessToken, error) {
	scopes, err := normalizeServiceTokenScopes(scopes)
	if err != nil {
		return CreatedAccessToken{}, err
	}
	now := time.Now().UTC()
	if !expiresAt.IsZero() {
		expiresAt = expiresAt.UTC()
		if !expiresAt.After(now) {
			return CreatedAccessToken{}, errors.New("token expiry must be in the future")
		}
		if expiresAt.After(now.Add(accessTokenMaxServiceDays * 24 * time.Hour)) {
			return CreatedAccessToken{}, fmt.Errorf("token expiry must be within %d days", accessTokenMaxServiceDays)
		}
	}
	return s.createAccessToken(username, name, scopes, expiresAt, true)
}

func (s *UserStore) createAccessToken(username, name string, scopes []string, expiresAt time.Time, forService bool) (CreatedAccessToken, error) {
	username, err := normalizeUsername(username)
	if err != nil {
		return CreatedAccessToken{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return CreatedAccessToken{}, errors.New("token name is required")
	}
	if len(name) > accessTokenMaxNameBytes {
		return CreatedAccessToken{}, fmt.Errorf("token name must be at most %d bytes", accessTokenMaxNameBytes)
	}
	now := time.Now().UTC()
	secretBytes := make([]byte, accessTokenSecretBytes)
	if _, err := rand.Read(secretBytes); err != nil {
		return CreatedAccessToken{}, err
	}
	idBytes := make([]byte, accessTokenIDBytes)
	if _, err := rand.Read(idBytes); err != nil {
		return CreatedAccessToken{}, err
	}
	secret := accessTokenPrefix + base64.RawURLEncoding.EncodeToString(secretBytes)
	sum := sha256.Sum256([]byte(secret))
	record := AccessTokenRecord{
		ID:        "at_" + base64.RawURLEncoding.EncodeToString(idBytes),
		Name:      name,
		Hash:      hex.EncodeToString(sum[:]),
		Scopes:    scopes,
		CreatedAt: now,
		ExpiresAt: expiresAt,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	users, err := s.loadLocked()
	if err != nil {
		return CreatedAccessToken{}, err
	}
	for i := range users {
		if users[i].Username != username || users[i].Disabled {
			continue
		}
		if (users[i].Role == RoleService) != forService {
			return CreatedAccessToken{}, errors.New("token kind does not match the account role")
		}
		users[i].AccessTokens = compactAccessTokens(users[i].AccessTokens, now)
		active := 0
		for _, token := range users[i].AccessTokens {
			if tokenActive(token, now) {
				active++
			}
		}
		if active >= accessTokenMaxPerUser {
			return CreatedAccessToken{}, fmt.Errorf("maximum %d active access tokens reached", accessTokenMaxPerUser)
		}
		users[i].AccessTokens = append(users[i].AccessTokens, record)
		if err := s.saveLocked(users); err != nil {
			return CreatedAccessToken{}, err
		}
		return CreatedAccessToken{PublicAccessToken: publicAccessToken(record), Secret: secret}, nil
	}
	return CreatedAccessToken{}, errors.New("user not found")
}

func compactAccessTokens(tokens []AccessTokenRecord, now time.Time) []AccessTokenRecord {
	kept := make([]AccessTokenRecord, 0, len(tokens))
	for _, token := range tokens {
		inactiveAt := token.ExpiresAt
		if token.RevokedAt != nil {
			inactiveAt = *token.RevokedAt
		}
		if !tokenActive(token, now) && now.Sub(inactiveAt) > accessTokenInactiveRetention {
			continue
		}
		kept = append(kept, token)
	}
	if len(kept) < accessTokenMaxStored {
		return kept
	}
	drop := len(kept) - (accessTokenMaxStored - 1)
	out := make([]AccessTokenRecord, 0, len(kept)-drop)
	for _, token := range kept {
		if drop > 0 && !tokenActive(token, now) {
			drop--
			continue
		}
		out = append(out, token)
	}
	return out
}

func (s *UserStore) ListAccessTokens(username string) ([]PublicAccessToken, error) {
	username, err := normalizeUsername(username)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	users, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	for _, user := range users {
		if user.Username != username || user.Disabled {
			continue
		}
		out := make([]PublicAccessToken, 0, len(user.AccessTokens))
		for _, token := range user.AccessTokens {
			out = append(out, publicAccessToken(token))
		}
		sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
		return out, nil
	}
	return nil, errors.New("user not found")
}

func (s *UserStore) RevokeAccessToken(username, id string) error {
	username, err := normalizeUsername(username)
	if err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("token id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	users, err := s.loadLocked()
	if err != nil {
		return err
	}
	for i := range users {
		if users[i].Username != username || users[i].Disabled {
			continue
		}
		for j := range users[i].AccessTokens {
			token := &users[i].AccessTokens[j]
			if token.ID != id {
				continue
			}
			if token.RevokedAt == nil {
				now := time.Now().UTC()
				token.RevokedAt = &now
			}
			return s.saveLocked(users)
		}
		return errors.New("token not found")
	}
	return errors.New("user not found")
}

// RevokeServiceAccessToken revokes a service account's token by ID alone, for
// an admin who does not know which account holds it. Only service accounts'
// tokens match; an admin's own tokens go through RevokeAccessToken.
func (s *UserStore) RevokeServiceAccessToken(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("token id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	users, err := s.loadLocked()
	if err != nil {
		return err
	}
	for i := range users {
		if users[i].Disabled || users[i].Role != RoleService {
			continue
		}
		for j := range users[i].AccessTokens {
			token := &users[i].AccessTokens[j]
			if token.ID != id {
				continue
			}
			if token.RevokedAt == nil {
				now := time.Now().UTC()
				token.RevokedAt = &now
			}
			return s.saveLocked(users)
		}
	}
	return errors.New("token not found")
}

func (s *UserStore) AuthenticateAccessToken(secret string) (AuthenticatedAccessToken, bool) {
	secret = strings.TrimSpace(secret)
	if !strings.HasPrefix(secret, accessTokenPrefix) || len(secret) > 256 {
		return AuthenticatedAccessToken{}, false
	}
	sum := sha256.Sum256([]byte(secret))
	want := []byte(hex.EncodeToString(sum[:]))
	now := time.Now().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return AuthenticatedAccessToken{}, false
	}
	// Scan the cached records in place; only the periodic LastUsedAt write
	// needs a private copy of the store.
	for i := range s.users {
		if s.users[i].Disabled {
			continue
		}
		for j := range s.users[i].AccessTokens {
			token := s.users[i].AccessTokens[j]
			if len(token.Hash) != len(want) || subtle.ConstantTimeCompare([]byte(token.Hash), want) != 1 {
				continue
			}
			if !tokenActive(token, now) || (token.ExpiresAt.IsZero() && s.users[i].Role != RoleService) {
				return AuthenticatedAccessToken{}, false
			}
			authenticated := AuthenticatedAccessToken{
				User: s.users[i].Username, Role: s.users[i].Role, ID: token.ID, Scopes: append([]string(nil), token.Scopes...),
				Suspended: s.users[i].Suspended,
			}
			if token.LastUsedAt == nil || now.Sub(*token.LastUsedAt) >= accessTokenLastUsedWriteInterval {
				users := cloneUserRecords(s.users)
				users[i].AccessTokens[j].LastUsedAt = &now
				_ = s.saveLocked(users)
			}
			return authenticated, true
		}
	}
	return AuthenticatedAccessToken{}, false
}

func normalizeAccessTokenScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		scopes = accessTokenDefaultScopes
	}
	seen := make(map[string]struct{}, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		scope = strings.ToLower(strings.TrimSpace(scope))
		if _, ok := accessTokenSupportedScopes[scope]; !ok {
			return nil, fmt.Errorf("unsupported access token scope %q", scope)
		}
		if _, ok := seen[scope]; ok {
			continue
		}
		seen[scope] = struct{}{}
		out = append(out, scope)
	}
	sort.Strings(out)
	return out, nil
}

func normalizeServiceTokenScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, errors.New("scopes are required for a service account token")
	}
	seen := make(map[string]struct{}, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		scope = strings.ToLower(strings.TrimSpace(scope))
		if _, ok := serviceTokenScopes[scope]; !ok {
			return nil, fmt.Errorf("a service account token cannot carry scope %q", scope)
		}
		if _, ok := seen[scope]; ok {
			continue
		}
		seen[scope] = struct{}{}
		out = append(out, scope)
	}
	sort.Strings(out)
	return out, nil
}

func sortedServiceTokenScopes() []string {
	out := make([]string, 0, len(serviceTokenScopes))
	for scope := range serviceTokenScopes {
		out = append(out, scope)
	}
	sort.Strings(out)
	return out
}

func publicAccessToken(token AccessTokenRecord) PublicAccessToken {
	public := PublicAccessToken{
		ID: token.ID, Name: token.Name, Scopes: append([]string(nil), token.Scopes...), CreatedAt: token.CreatedAt,
		LastUsedAt: token.LastUsedAt, RevokedAt: token.RevokedAt,
	}
	if !token.ExpiresAt.IsZero() {
		expires := token.ExpiresAt
		public.ExpiresAt = &expires
	}
	return public
}
