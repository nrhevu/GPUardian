package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuardian/internal/model"
)

func (f *leaseFixture) adminCookie() *http.Cookie {
	return testSessionCookie(f.t, f.server, "admin", RoleAdmin)
}

func (f *leaseFixture) admin(method, path, body string) *httptest.ResponseRecorder {
	return requestJSON(f.handler, method, path, body, f.adminCookie())
}

func TestServiceAccountCannotLogIn(t *testing.T) {
	f := newLeaseFixture(t)
	for _, password := range []string{"", "svc", "a-long-enough-password", "password_hash"} {
		body, _ := json.Marshal(map[string]string{"username": "svc", "password": password})
		recorder := f.call(http.MethodPost, "/api/login", string(body), "")
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("login with password %q = %d, want 401", password, recorder.Code)
		}
		if strings.Contains(recorder.Header().Get("Set-Cookie"), sessionCookieName) {
			t.Fatal("a service account got a session cookie")
		}
	}
	if _, err := f.server.Users.Authenticate("svc", "a-long-enough-password"); err == nil {
		t.Fatal("Authenticate accepted a service account")
	}
	if _, err := f.server.Users.ChangePassword("svc", "x", "a-long-enough-password"); err == nil {
		t.Fatal("ChangePassword accepted a service account")
	}
}

func TestServiceAccountsHaveNoManagedKey(t *testing.T) {
	f := newLeaseFixture(t)
	master := bytes.Repeat([]byte{7}, 32)
	if err := f.server.Users.InitializeFixedKeys(master); err != nil {
		t.Fatal(err)
	}
	keys, err := f.server.Users.FixedKeys()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if key.Owner == "svc" {
			t.Fatalf("service account has a user key: %+v", key)
		}
	}
	if len(keys) != 2 {
		t.Fatalf("keys = %+v, want one for admin and one for alice", keys)
	}
	verifiers, _ := f.server.Users.FixedKeyVerifiers()
	for _, verifier := range verifiers {
		if verifier.Owner == "svc" {
			t.Fatalf("service account has a key verifier to sync to nodes: %+v", verifier)
		}
	}
	if _, err := f.server.Users.RevealFixedKey("svc"); err == nil {
		t.Fatal("RevealFixedKey returned a key for a service account")
	}
	if _, err := f.server.Users.RegenerateFixedKey("svc"); err == nil {
		t.Fatal("RegenerateFixedKey made a key for a service account")
	}
}

func TestUsersFileWithoutServiceFieldsLoadsUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	legacy := `[
  {"username":"admin","role":"admin","password_hash":"sha256$00$00","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
  {"username":"alice","role":"user","password_hash":"x","key_id":"uk_1","key_hash":"h","key_version":1,"key_cipher":"c","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z",
   "mcp_access_tokens":[{"id":"at_1","name":"old","hash":"abc","scopes":["nodes:read"],"created_at":"2026-01-01T00:00:00Z","expires_at":"2099-01-01T00:00:00Z"}]}
]`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewUserStore(path)
	users, err := store.List()
	if err != nil || len(users) != 2 {
		t.Fatalf("users = %+v, err = %v", users, err)
	}
	for _, user := range users {
		if user.AllowedNodes != nil || user.GPUQuota != 0 || user.Disabled {
			t.Errorf("%s gained service fields: %+v", user.Username, user)
		}
	}
	record, found, err := store.Get("alice")
	if err != nil || !found || record.Role != RoleUser || len(record.AccessTokens) != 1 || record.KeyID != "uk_1" {
		t.Fatalf("alice = %+v, found = %v, err = %v", record, found, err)
	}
	tokens, err := store.ListAccessTokens("alice")
	if err != nil || len(tokens) != 1 || tokens[0].ExpiresAt == nil || tokens[0].ExpiresAt.Year() != 2099 {
		t.Fatalf("tokens = %+v, err = %v", tokens, err)
	}
	if _, err := store.CreateAccessToken("alice", "new", nil, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	rewritten, _ := os.ReadFile(path)
	for _, field := range []string{"allowed_nodes", "gpu_quota", "suspended"} {
		if strings.Contains(string(rewritten), field) {
			t.Errorf("rewritten users file mentions %s:\n%s", field, rewritten)
		}
	}
}

func TestAdminCreatesEditsAndDeletesServiceAccounts(t *testing.T) {
	f := newLeaseFixture(t)
	create := func(body string) *httptest.ResponseRecorder { return f.admin(http.MethodPost, "/api/users", body) }
	node := func(id string) string { return `"` + id + `"` }

	created := wantStatus(t, create(fmt.Sprintf(`{"username":"inx","role":"service","allowed_nodes":[%s,%s],"gpu_quota":8}`, node(f.nodeB), node(f.nodeA))), http.StatusCreated, "")
	wantNodes := []string{f.nodeA, f.nodeB}
	slices.Sort(wantNodes)
	if created["role"] != "service" || created["gpu_quota"] != float64(8) || fmt.Sprint(created["allowed_nodes"]) != fmt.Sprint(wantNodes) {
		t.Fatalf("created = %v", created)
	}
	bad := map[string]string{
		"password given":  `{"username":"x1","role":"service","password":"a-long-enough-password","allowed_nodes":["` + f.nodeA + `"],"gpu_quota":1}`,
		"unknown node":    `{"username":"x2","role":"service","allowed_nodes":["srv_nope"],"gpu_quota":1}`,
		"no nodes":        `{"username":"x3","role":"service","gpu_quota":1}`,
		"zero quota":      `{"username":"x4","role":"service","allowed_nodes":["` + f.nodeA + `"],"gpu_quota":0}`,
		"quota too large": `{"username":"x5","role":"service","allowed_nodes":["` + f.nodeA + `"],"gpu_quota":100000}`,
		"duplicate name":  `{"username":"inx","role":"service","allowed_nodes":["` + f.nodeA + `"],"gpu_quota":1}`,
	}
	for name, body := range bad {
		t.Run(name, func(t *testing.T) { wantStatus(t, create(body), http.StatusBadRequest, "") })
	}
	if recorder := requestJSON(f.handler, http.MethodPost, "/api/users", `{"username":"zz","role":"service","allowed_nodes":["`+f.nodeA+`"],"gpu_quota":1}`,
		testSessionCookie(t, f.server, "alice", RoleUser)); recorder.Code != http.StatusForbidden {
		t.Fatalf("a user created a service account: %d", recorder.Code)
	}

	var listed []map[string]any
	if err := json.Unmarshal(f.admin(http.MethodGet, "/api/users", "").Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	var inx map[string]any
	for _, user := range listed {
		if user["username"] == "inx" {
			inx = user
		}
	}
	if inx == nil || inx["role"] != "service" || inx["gpu_quota"] != float64(8) {
		t.Fatalf("users = %v", listed)
	}

	patched := wantStatus(t, f.admin(http.MethodPatch, "/api/users", fmt.Sprintf(`{"username":"inx","allowed_nodes":[%s],"gpu_quota":2,"disabled":true}`, node(f.nodeB))), http.StatusOK, "")
	if patched["gpu_quota"] != float64(2) || patched["disabled"] != true || fmt.Sprint(patched["allowed_nodes"]) != fmt.Sprint([]any{f.nodeB}) {
		t.Fatalf("patched = %v", patched)
	}
	patched = wantStatus(t, f.admin(http.MethodPatch, "/api/users", `{"username":"inx","disabled":false}`), http.StatusOK, "")
	if patched["gpu_quota"] != float64(2) || patched["disabled"] != nil {
		t.Fatalf("a partial patch changed other fields: %v", patched)
	}
	for name, body := range map[string]string{
		"patch a human":      `{"username":"alice","gpu_quota":3}`,
		"patch unknown":      `{"username":"nobody","gpu_quota":3}`,
		"patch zero quota":   `{"username":"inx","gpu_quota":0}`,
		"patch unknown node": `{"username":"inx","allowed_nodes":["srv_nope"]}`,
		"patch empty nodes":  `{"username":"inx","allowed_nodes":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			wantStatus(t, f.admin(http.MethodPatch, "/api/users", body), http.StatusBadRequest, "")
		})
	}

	wantStatus(t, f.admin(http.MethodDelete, "/api/users", `{"username":"inx"}`), http.StatusOK, "")
	if _, found, _ := f.server.Users.Get("inx"); found {
		t.Fatal("deleted service account is still there")
	}
	if recorder := create(`{"username":"inx","role":"service","allowed_nodes":["` + f.nodeA + `"],"gpu_quota":1}`); recorder.Code != http.StatusBadRequest {
		t.Fatalf("a deleted name was reused: %d", recorder.Code)
	}
}

func TestDeletingServiceAccountEndsItsLeasesAndTokens(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 2)
	wantStatus(t, f.admin(http.MethodDelete, "/api/users", `{"username":"svc"}`), http.StatusOK, "")
	if len(f.node.endCalls) != 1 || f.node.endCalls[0].LeaseID != id || f.node.endCalls[0].Reason != model.LeaseEndRevoked || f.node.active() != 0 {
		t.Fatalf("node end calls = %+v, active = %d", f.node.endCalls, f.node.active())
	}
	row, _, _ := f.server.History.Lease(context.Background(), "svc", id)
	if row.State != "revoked" {
		t.Fatalf("lease state = %s", row.State)
	}
	wantStatus(t, f.do(http.MethodGet, "/api/leases", ""), http.StatusUnauthorized, "unauthenticated")
}

// An admin deleting the account ends its leases, so a lease still pending
// then ends revoked like an active one.
func TestDeletingServiceAccountRevokesItsPendingLease(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.lostPendingLease("k")
	wantStatus(t, f.admin(http.MethodDelete, "/api/users", `{"username":"svc"}`), http.StatusOK, "")
	if row := f.row(id); row.State != "revoked" || row.EndReason != "revoked" || row.EndedAt == nil {
		t.Fatalf("lease = %s (%s), ended at %v", row.State, row.EndReason, row.EndedAt)
	}
}

func TestAdminIssuesListsAndRevokesServiceTokens(t *testing.T) {
	f := newLeaseFixture(t)
	path := "/api/users/svc/access-tokens"
	noExpiry := wantStatus(t, f.admin(http.MethodPost, path, `{"name":"inx prod","scopes":["leases:write","leases:read","nodes:read"]}`), http.StatusCreated, "")
	secret, _ := noExpiry["secret"].(string)
	if !strings.HasPrefix(secret, "ga_") || noExpiry["expires_at"] != nil || fmt.Sprint(noExpiry["scopes"]) != "[leases:read leases:write nodes:read]" {
		t.Fatalf("token = %v", noExpiry)
	}
	if recorder := f.call(http.MethodGet, "/api/leases", "", secret); recorder.Code != http.StatusOK {
		t.Fatalf("the new token was refused: %d %s", recorder.Code, recorder.Body.String())
	}
	expiring := wantStatus(t, f.admin(http.MethodPost, path, `{"name":"short","scopes":["leases:read"],"expiry_days":30}`), http.StatusCreated, "")
	if expiring["expires_at"] == nil {
		t.Fatalf("token = %v", expiring)
	}

	listing := wantStatus(t, f.admin(http.MethodGet, path, ""), http.StatusOK, "")
	tokens := listing["tokens"].([]any)
	if len(tokens) != 3 || fmt.Sprint(listing["supported_scopes"]) != "[leases:read leases:write nodes:read]" {
		t.Fatalf("listing = %v", listing)
	}
	for _, token := range tokens {
		if _, leaked := token.(map[string]any)["secret"]; leaked {
			t.Fatal("the token list leaks a secret")
		}
	}

	rotated := f.serviceToken("svc", accessTokenScopeLeasesRead)
	wantStatus(t, f.admin(http.MethodDelete, path+"/"+noExpiry["id"].(string), ""), http.StatusOK, "")
	wantStatus(t, f.call(http.MethodGet, "/api/leases", "", secret), http.StatusUnauthorized, "unauthenticated")
	wantStatus(t, f.call(http.MethodGet, "/api/leases", "", rotated), http.StatusOK, "")

	wantStatus(t, f.admin(http.MethodDelete, "/api/access-tokens/"+expiring["id"].(string), ""), http.StatusOK, "")
	wantStatus(t, f.admin(http.MethodDelete, "/api/access-tokens/"+expiring["id"].(string), ""), http.StatusOK, "")
	wantStatus(t, f.admin(http.MethodDelete, "/api/access-tokens/at_missing", ""), http.StatusNotFound, "")
}

func TestServiceTokenRulesOnScopesExpiryAndOwner(t *testing.T) {
	f := newLeaseFixture(t)
	path := "/api/users/svc/access-tokens"
	bad := map[string]string{
		"no scopes":               `{"name":"t"}`,
		"history scope":           `{"name":"t","scopes":["history:read"]}`,
		"reservation scope":       `{"name":"t","scopes":["leases:read","reservations:write"]}`,
		"no name":                 `{"scopes":["leases:read"]}`,
		"zero expiry_days":        `{"name":"t","scopes":["leases:read"],"expiry_days":0}`,
		"expiry beyond ten years": `{"name":"t","scopes":["leases:read"],"expiry_days":4000}`,
	}
	for name, body := range bad {
		t.Run(name, func(t *testing.T) { wantStatus(t, f.admin(http.MethodPost, path, body), http.StatusBadRequest, "") })
	}
	for _, other := range []string{"/api/users/alice/access-tokens", "/api/users/nobody/access-tokens"} {
		wantStatus(t, f.admin(http.MethodPost, other, `{"name":"t","scopes":["leases:read"]}`), http.StatusNotFound, "")
		wantStatus(t, f.admin(http.MethodGet, other, ""), http.StatusNotFound, "")
	}
	if recorder := requestJSON(f.handler, http.MethodPost, path, `{"name":"t","scopes":["leases:read"]}`, testSessionCookie(t, f.server, "alice", RoleUser)); recorder.Code != http.StatusForbidden {
		t.Fatalf("a user issued a service token: %d", recorder.Code)
	}
	if recorder := f.call(http.MethodPost, path, `{"name":"t","scopes":["leases:read"]}`, f.token); recorder.Code != http.StatusForbidden {
		t.Fatalf("a service token issued a token: %d", recorder.Code)
	}

	if _, err := f.server.Users.CreateAccessToken("alice", "forever", []string{"nodes:read"}, time.Time{}); err == nil {
		t.Fatal("a user's token can have no expiry")
	}
	if _, err := f.server.Users.CreateAccessToken("alice", "lease", []string{"leases:write"}, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("a user's token can carry a lease scope")
	}
	if _, err := f.server.Users.CreateAccessToken("svc", "own", []string{"nodes:read"}, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("a service account got a token by the user path")
	}
	if _, err := f.server.Users.CreateServiceAccessToken("alice", "t", []string{"leases:read"}, time.Time{}); err == nil {
		t.Fatal("a user got a token by the service path")
	}
}

func TestUsersCanStillIssueOwnTokensWithExpiry(t *testing.T) {
	f := newLeaseFixture(t)
	cookie := testSessionCookie(t, f.server, "alice", RoleUser)
	created := requestJSON(f.handler, http.MethodPost, "/api/access-tokens", `{"name":"mine","scopes":["nodes:read"],"expiry_days":7}`, cookie)
	body := wantStatus(t, created, http.StatusCreated, "")
	if body["expires_at"] == nil {
		t.Fatalf("token = %v", body)
	}
	if recorder := requestJSON(f.handler, http.MethodPost, "/api/access-tokens", `{"name":"mine","scopes":["leases:write"]}`, cookie); recorder.Code != http.StatusBadRequest {
		t.Fatalf("a user requested a lease scope: %d", recorder.Code)
	}
}

func TestServiceTokenIsRefusedOutsideTheLeaseAPI(t *testing.T) {
	f := newLeaseFixture(t)
	everything := f.serviceToken("svc", accessTokenScopeLeasesRead, accessTokenScopeLeasesWrite, accessTokenScopeNodesRead)
	calls := []struct{ method, path, body string }{
		{http.MethodGet, "/api/session", ""},
		{http.MethodGet, "/api/servers", ""},
		{http.MethodGet, "/api/fleet/snapshot", ""},
		{http.MethodGet, "/api/fleet/snapshot?compact=1", ""},
		{http.MethodGet, "/api/node-layout", ""},
		{http.MethodGet, "/api/keys", ""},
		{http.MethodPost, "/api/keys/svc/reveal", ""},
		{http.MethodPost, "/api/servers/" + f.nodeA + "/reservations", `{"gpus":[0]}`},
		{http.MethodPost, "/api/servers/" + f.nodeA + "/allow", `{"mode":"docker"}`},
		{http.MethodPost, "/api/servers/" + f.nodeA + "/revoke", `{"id":"x"}`},
		{http.MethodPost, "/api/servers/" + f.nodeA + "/show-key", `{"id":"x"}`},
		{http.MethodGet, "/api/history/summary", ""},
		{http.MethodGet, "/api/history/search", ""},
		{http.MethodGet, "/api/history/sessions", ""},
		{http.MethodGet, "/api/users", ""},
		{http.MethodPost, "/api/users", `{"username":"x","role":"admin","password":"a-long-enough-password"}`},
		{http.MethodGet, "/api/access-tokens", ""},
		{http.MethodPost, "/api/access-tokens", `{"name":"t"}`},
		{http.MethodGet, "/api/users/svc/access-tokens", ""},
		{http.MethodPost, "/api/password", `{}`},
		{http.MethodGet, "/api/events", ""},
	}
	for _, call := range calls {
		t.Run(call.method+" "+call.path, func(t *testing.T) {
			recorder := f.call(call.method, call.path, call.body, everything)
			wantStatus(t, recorder, http.StatusForbidden, "forbidden")
		})
	}
	wantStatus(t, f.call(http.MethodGet, "/api/capacity", "", everything), http.StatusOK, "")
	wantStatus(t, f.call(http.MethodGet, "/api/leases", "", everything), http.StatusOK, "")
}

func TestLeaseAPIRefusesEveryoneButAServiceAccountWithTheScope(t *testing.T) {
	f := newLeaseFixture(t)
	user, err := f.server.Users.CreateAccessToken("alice", "u", []string{"nodes:read", "history:read"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := f.server.Users.CreateAccessToken("admin", "a", []string{"nodes:read"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	readOnly := f.serviceToken("svc", accessTokenScopeLeasesRead)
	writeOnly := f.serviceToken("svc", accessTokenScopeLeasesWrite)
	nodesOnly := f.serviceToken("svc", accessTokenScopeNodesRead)
	revoked, revokedID := f.serviceTokenWithID("svc", accessTokenScopeLeasesRead)
	id := f.createActive("k", 1)
	for _, secret := range []string{user.Secret, admin.Secret} {
		for _, path := range []string{"/api/leases", "/api/capacity", "/api/leases/" + id} {
			wantStatus(t, f.call(http.MethodGet, path, "", secret), http.StatusForbidden, "forbidden")
		}
		wantStatus(t, f.call(http.MethodPost, "/api/leases", f.createBody("x", 1), secret), http.StatusForbidden, "forbidden")
		wantStatus(t, f.call(http.MethodDelete, "/api/leases/"+id, "", secret), http.StatusForbidden, "forbidden")
	}
	for _, header := range []string{"", "Bearer", "Bearer ga_unknown", "Basic abc", "ga_x"} {
		wantStatus(t, f.callAuth(http.MethodGet, "/api/leases", header, nil), http.StatusUnauthorized, "unauthenticated")
	}
	wantStatus(t, f.callAuth(http.MethodGet, "/api/leases", "", f.adminCookie()), http.StatusUnauthorized, "unauthenticated")

	wantStatus(t, f.call(http.MethodGet, "/api/leases", "", readOnly), http.StatusOK, "")
	wantStatus(t, f.call(http.MethodGet, "/api/leases/"+id, "", readOnly), http.StatusOK, "")
	wantStatus(t, f.call(http.MethodPost, "/api/leases", f.createBody("y", 1), readOnly), http.StatusForbidden, "forbidden")
	wantStatus(t, f.call(http.MethodDelete, "/api/leases/"+id, "", readOnly), http.StatusForbidden, "forbidden")
	wantStatus(t, f.call(http.MethodGet, "/api/leases", "", writeOnly), http.StatusForbidden, "forbidden")
	wantStatus(t, f.call(http.MethodPost, "/api/leases/"+id+"/renew", `{"ttl_seconds":600}`, writeOnly), http.StatusOK, "")
	wantStatus(t, f.call(http.MethodGet, "/api/capacity", "", writeOnly), http.StatusForbidden, "forbidden")
	wantStatus(t, f.call(http.MethodGet, "/api/capacity", "", nodesOnly), http.StatusOK, "")
	wantStatus(t, f.call(http.MethodGet, "/api/leases", "", nodesOnly), http.StatusForbidden, "forbidden")

	if err := f.server.Users.RevokeServiceAccessToken(revokedID); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, f.call(http.MethodGet, "/api/leases", "", revoked), http.StatusUnauthorized, "unauthenticated")

	disabled := true
	if _, err := f.server.Users.UpdateService("svc", ServiceAccountPatch{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, f.do(http.MethodGet, "/api/leases", ""), http.StatusForbidden, "forbidden")
}

// Deleting a node takes it out of every service account's allowed_nodes, so
// the admin can still edit an account whose list named it.
func TestDeletingANodeRemovesItFromAllowedNodes(t *testing.T) {
	f := newLeaseFixture(t)
	f.allowOnly(f.nodeA, f.nodeB)
	if _, err := f.server.Users.CreateService("solo", []string{f.nodeA}, 2); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, f.admin(http.MethodDelete, "/api/servers/"+f.nodeA, ""), http.StatusOK, "")
	svc, _, _ := f.server.Users.Get("svc")
	solo, _, _ := f.server.Users.Get("solo")
	if !slices.Equal(svc.AllowedNodes, []string{f.nodeB}) || len(solo.AllowedNodes) != 0 {
		t.Fatalf("allowed_nodes after the delete: svc %v, solo %v", svc.AllowedNodes, solo.AllowedNodes)
	}
	patched := wantStatus(t, f.admin(http.MethodPatch, "/api/users", `{"username":"solo","gpu_quota":3,"disabled":true}`), http.StatusOK, "")
	if patched["gpu_quota"] != float64(3) || patched["disabled"] != true {
		t.Fatalf("patched = %v", patched)
	}
	wantStatus(t, f.admin(http.MethodPatch, "/api/users", `{"username":"solo","allowed_nodes":["`+f.nodeB+`"]}`), http.StatusOK, "")
}

// A users file written before deletes cleaned allowed_nodes can still name a
// deleted node. Quota and the disabled flag must stay editable.
func TestStaleAllowedNodeDoesNotBlockOtherEdits(t *testing.T) {
	f := newLeaseFixture(t)
	if err := f.server.Registry.Delete(f.nodeA); err != nil {
		t.Fatal(err)
	}
	patched := wantStatus(t, f.admin(http.MethodPatch, "/api/users", `{"username":"svc","gpu_quota":2,"disabled":true}`), http.StatusOK, "")
	if patched["gpu_quota"] != float64(2) || patched["disabled"] != true {
		t.Fatalf("patched = %v", patched)
	}
}
