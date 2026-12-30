package web

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gpuardian/internal/config"
	"gpuardian/internal/history"
	"gpuardian/internal/httpgzip"
	"gpuardian/internal/model"
	"gpuardian/internal/netlimit"
	"gpuardian/internal/protocol"
)

type Server struct {
	Cfg      config.Config
	Registry *Registry
	Layout   *NodeLayoutStore
	Users    *UserStore
	Client   NodeAPI
	History  *history.Store

	events              *fleetEvents
	fleetCacheMu        sync.Mutex
	fleetCache          fleetSnapshot
	fleetCacheAt        time.Time
	fleetCacheOK        bool
	fleetCacheTTL       time.Duration
	fleetRefresh        *fleetRefreshCall
	lastSnapMu          sync.Mutex
	lastSnap            map[string]lastNodeSnapshot
	now                 func() time.Time
	sessionKey          []byte
	sessionKeyErr       error
	loginMu             sync.Mutex
	loginAttempts       map[string]loginAttempt
	requestMu           sync.Mutex
	activeUsers         map[string]int
	activeTotal         int
	activeNonAdmin      int
	historySyncMu       sync.Mutex
	historySync         map[string]historySyncState
	managedKeyAuthority string
	managedKeySync      chan struct{}
	managedKeyMu        sync.Mutex
	managedKeyNode      map[string]managedKeyNodeState
	managedKeySnapMu    sync.Mutex
	managedKeySnap      managedKeySnapshotCache
	nodeInfoMu          sync.Mutex
	nodeInfo            map[string]nodeInfoEntry
	reconcileMu         sync.Mutex
	reconcileSeen       map[string]reconcileState
	leaseLimiter        *leaseRateLimiter
	leaseNudge          chan struct{}
	leaseCreates        leaseCreateFlights
}

type reconcileState struct {
	groups string
	at     time.Time
}

type addServerRequest struct {
	Name          string `json:"name"`
	Endpoint      string `json:"endpoint"`
	RootKey       string `json:"root_key"`
	TLSSkipVerify bool   `json:"tls_skip_verify,omitempty"`
}

type renameServerRequest struct {
	Name string `json:"name"`
}

type archiveServerRequest struct {
	Archived bool `json:"archived"`
}

type createUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Role     string `json:"role,omitempty"`
	// AllowedNodes and GPUQuota are for role "service", which takes no password.
	AllowedNodes []string `json:"allowed_nodes,omitempty"`
	GPUQuota     int      `json:"gpu_quota,omitempty"`
}

type updateUserRequest struct {
	Username     string    `json:"username"`
	AllowedNodes *[]string `json:"allowed_nodes,omitempty"`
	GPUQuota     *int      `json:"gpu_quota,omitempty"`
	Disabled     *bool     `json:"disabled,omitempty"`
}

type deleteUserRequest struct {
	Username string `json:"username"`
}

type showKeyRequest struct {
	ID      string `json:"id"`
	RootKey string `json:"root_key,omitempty"`
}

type fleetSnapshot struct {
	Servers []serverSnapshot `json:"servers"`
}

type fleetRefreshCall struct {
	done   chan struct{}
	result fleetSnapshot
	err    error
}

const (
	fleetRefreshTimeout = 20 * time.Second
	fleetNodeTimeout    = 4 * time.Second
	// A refresh waits for the slowest node (up to fleetNodeTimeout). Callers
	// holding recently expired data wait this long, then get that data.
	fleetStaleWait   = 750 * time.Millisecond
	fleetMaxStaleAge = 30 * time.Second
	// A node whose snapshot fetch fails keeps showing its last good snapshot,
	// marked stale, for this long before it is reported offline.
	fleetNodeStaleGrace = 30 * time.Second
	// History reconciliation only needs to run when a node's live reservation
	// groups change; this interval catches sessions recorded in between.
	fleetReconcileInterval       = 30 * time.Second
	maxFleetWorkers              = 16
	maxNodeSnapshotRecords       = 4096
	maxNodeSnapshotProcesses     = 2048
	maxFleetSnapshotRecords      = 32768
	maxFleetSnapshotProcesses    = 8192
	maxFleetSnapshotRetainedSize = 32 << 20
	maxFleetErrorBytes           = 1024
	maxWebHTTPConnections        = 256
	maxAuthenticatedRequests     = 64
	maxAuthenticatedRequestsUser = 8
	// A service account is one control plane acting for many runs.
	maxAuthenticatedRequestsService = 24
	reservedAdminRequests           = 8
)

type fleetSnapshotBudget struct {
	mu        sync.Mutex
	records   int
	processes int
	bytes     int64
}

type serverSnapshot struct {
	Server   PublicServerRecord  `json:"server"`
	Online   bool                `json:"online"`
	Error    string              `json:"error,omitempty"`
	Snapshot *model.NodeSnapshot `json:"snapshot,omitempty"`
	// Stale marks a snapshot kept from SnapshotAt because the latest fetch
	// failed with Error.
	Stale      bool      `json:"stale,omitempty"`
	SnapshotAt time.Time `json:"snapshot_at,omitzero"`
	// LeaseRefs maps the lease_id of a reservation in Snapshot to the
	// https ref_url its lease was created with, for leases that have one.
	LeaseRefs map[string]string `json:"lease_refs,omitempty"`
}

type lastNodeSnapshot struct {
	snapshot model.NodeSnapshot
	at       time.Time
}

func New(cfg config.Config) *Server {
	sessionKey, sessionKeyErr := loadOrCreateSessionKey(cfg.WebSessionKey)
	return &Server{
		Cfg:            cfg,
		Registry:       NewRegistry(cfg.WebRegistry, cfg.WebAllowInsecureNodes),
		Layout:         NewNodeLayoutStore(filepath.Join(filepath.Dir(cfg.WebRegistry), "node-layout.json")),
		Users:          NewUserStore(cfg.WebUsers),
		Client:         NodeClient{Timeout: 4 * time.Second, AllowInsecureNodes: cfg.WebAllowInsecureNodes},
		fleetCacheTTL:  time.Second,
		now:            time.Now,
		sessionKey:     sessionKey,
		sessionKeyErr:  sessionKeyErr,
		loginAttempts:  make(map[string]loginAttempt),
		activeUsers:    make(map[string]int),
		historySync:    make(map[string]historySyncState),
		managedKeySync: make(chan struct{}, 1),
		managedKeyNode: make(map[string]managedKeyNodeState),
		events:         newFleetEvents(),
		leaseLimiter:   newLeaseRateLimiter(leaseRequestsPerMin, leaseRatePeriod),
		leaseNudge:     make(chan struct{}, 1),
	}
}

func (s *Server) Run(ctx context.Context) error {
	if s.sessionKeyErr != nil {
		return fmt.Errorf("initialize web session key: %w", s.sessionKeyErr)
	}
	if len(s.sessionKey) != sessionKeyBytes {
		return errors.New("web session key is unavailable")
	}
	if (s.Cfg.WebTLSCert == "") != (s.Cfg.WebTLSKey == "") {
		return errors.New("both GPUARDIAN_WEB_TLS_CERT and GPUARDIAN_WEB_TLS_KEY are required for TLS")
	}
	if s.Cfg.WebTLSCert == "" && !s.Cfg.WebAllowInsecure {
		return errors.New("refusing web HTTP listener without TLS; configure TLS or explicitly set GPUARDIAN_WEB_ALLOW_INSECURE=1")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.Cfg.WebTLSCert != "" {
		certificate, err := tls.LoadX509KeyPair(s.Cfg.WebTLSCert, s.Cfg.WebTLSKey)
		if err != nil {
			return fmt.Errorf("load web TLS certificate: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{certificate}
	}
	if err := s.Users.BootstrapAdmin(s.Cfg.WebUser, s.Cfg.WebPassword); err != nil {
		return err
	}
	userKeyMaster, err := loadOrCreateUserKeyMaster(s.Cfg.WebUserKey, s.Users)
	if err != nil {
		return fmt.Errorf("initialize web user-key master: %w", err)
	}
	if err := s.Users.InitializeFixedKeys(userKeyMaster); err != nil {
		return fmt.Errorf("initialize fixed user keys: %w", err)
	}
	s.managedKeyAuthority = deriveManagedKeyAuthority(userKeyMaster)
	historyPath := strings.TrimSpace(s.Cfg.WebDB)
	if historyPath == "" {
		historyPath = filepath.Join(filepath.Dir(s.Cfg.WebRegistry), "history.db")
	}
	historyStore, err := history.Open(historyPath)
	if err != nil {
		return fmt.Errorf("initialize history database: %w", err)
	}
	s.History = historyStore
	defer historyStore.Close()
	go s.runHistoryCollector(ctx)
	go s.runHistoryRetention(ctx)
	go s.runManagedKeySync(ctx)
	go s.runLeaseReconciler(ctx)
	httpServer := &http.Server{
		Addr:              s.Cfg.WebAddr,
		Handler:           s.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
		TLSConfig:         tlsConfig,
	}
	httpServer.RegisterOnShutdown(s.events.close)
	listener, err := net.Listen("tcp", s.Cfg.WebAddr)
	if err != nil {
		return err
	}
	listener = netlimit.NewListener(listener, maxWebHTTPConnections)
	defer listener.Close()
	serveDone := make(chan struct{})
	defer close(serveDone)
	go func() {
		select {
		case <-ctx.Done():
		case <-serveDone:
			return
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	var serveErr error
	if s.Cfg.WebTLSCert != "" {
		serveErr = httpServer.ServeTLS(listener, "", "")
	} else {
		serveErr = httpServer.Serve(listener)
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}
	return serveErr
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/login", s.handleLogin)
	if s.Cfg.WebAllowRegistration {
		mux.HandleFunc("/api/register", s.handleRegister)
	}
	mux.HandleFunc("/api/session", s.handleSession)
	mux.HandleFunc("/api/logout", s.requireBrowserSession(s.handleLogout))
	mux.HandleFunc("/api/password", s.requireBrowserSession(s.handleChangePassword))
	mux.HandleFunc("/api/users", s.requireBrowserAdmin(s.handleUsers))
	mux.HandleFunc("/api/users/", s.requireBrowserAdmin(s.handleServiceAccountTokens))
	mux.HandleFunc("/api/access-tokens", s.requireBrowserSession(s.handleAccessTokens))
	mux.HandleFunc("/api/access-tokens/", s.requireBrowserSession(s.handleAccessTokens))
	mux.HandleFunc("/api/keys", s.requireSession(s.handleKeys))
	mux.HandleFunc("/api/keys/", s.requireSession(s.handleKeys))
	mux.HandleFunc("/api/servers", s.requireSession(s.handleServers))
	mux.HandleFunc("/api/servers/", s.requireSession(s.handleServerAction))
	mux.HandleFunc("/api/node-layout", s.requireSession(s.handleNodeLayout))
	mux.HandleFunc("/api/fleet/snapshot", s.requireSession(s.handleFleetSnapshot))
	mux.HandleFunc("/api/leases", s.handleLeases)
	mux.HandleFunc("/api/leases/", s.handleLeases)
	mux.HandleFunc("/api/capacity", s.handleCapacity)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/history/summary", s.requireSession(s.handleHistorySummary))
	mux.HandleFunc("/api/history/search", s.requireSession(s.handleHistorySearch))
	mux.HandleFunc("/api/history/sessions", s.requireSession(s.handleHistorySessions))
	mux.HandleFunc("/api/history/sessions/", s.requireSession(s.handleHistorySessionAction))
	mux.HandleFunc("/", s.handleStatic)
	return s.securityMiddleware(httpgzip.Middleware(mux))
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	session, _ := currentSession(r)
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/keys"), "/")
	if path == "" {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if !requireAccessTokenScope(w, r, accessTokenScopeKeysRead) {
			return
		}
		keys, err := s.Users.FixedKeys()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if session.Role != RoleAdmin {
			filtered := keys[:0]
			for _, key := range keys {
				if sameOwner(key.Owner, session.User) {
					filtered = append(filtered, key)
				}
			}
			keys = filtered
		}
		// Per-node sync status is the same for every key and large for admins;
		// return it only to callers that ask for it.
		if queryIncludes(r, "node_sync") {
			nodeSync := s.managedKeyStatuses()
			for i := range keys {
				keys[i].NodeSync = nodeSync
			}
		}
		writeJSON(w, http.StatusOK, keys)
		return
	}
	parts := strings.Split(path, "/")
	if len(parts) != 2 || (parts[1] != "reveal" && parts[1] != "regenerate") {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	requiredScope := accessTokenScopeKeysReveal
	if parts[1] == "regenerate" {
		requiredScope = accessTokenScopeKeysRotate
	}
	if !requireAccessTokenScope(w, r, requiredScope) {
		return
	}
	username := parts[0]
	if session.Role != RoleAdmin && !sameOwner(username, session.User) {
		writeJSONError(w, http.StatusForbidden, "key access denied")
		return
	}
	var key FixedUserKey
	var err error
	if parts[1] == "reveal" {
		key, err = s.Users.RevealFixedKey(username)
	} else {
		key, err = s.Users.RegenerateFixedKey(username)
		if err == nil {
			s.requestManagedKeySync()
		}
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, key)
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		users, err := s.Users.List()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, users)
	case http.MethodPost:
		var req createUserRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if normalizeRole(req.Role) == RoleService {
			s.createServiceAccount(w, req)
			return
		}
		user, err := s.Users.Create(req.Username, req.Password, req.Role)
		if err != nil {
			if errors.Is(err, errPasswordWorkBusy) {
				w.Header().Set("Retry-After", "1")
				writeJSONError(w, http.StatusTooManyRequests, "password service is temporarily busy; try again")
				return
			}
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.requestManagedKeySync()
		writeJSON(w, http.StatusCreated, user)
	case http.MethodPatch:
		var req updateUserRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.updateServiceAccount(w, req)
	case http.MethodDelete:
		session, _ := currentSession(r)
		var req deleteUserRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if sameOwner(req.Username, session.User) {
			writeJSONError(w, http.StatusBadRequest, "cannot delete the current user")
			return
		}
		doomed, found, _ := s.Users.Get(req.Username)
		if err := s.Users.Delete(req.Username); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if found && doomed.Role == RoleService {
			s.endAccountLeases(r.Context(), doomed.Username)
		}
		s.requestManagedKeySync()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleServers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !requireAccessTokenScope(w, r, accessTokenScopeNodesRead) {
			return
		}
		records, err := s.Registry.PublicList()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, records)
	case http.MethodPost:
		if rejectAccessToken(w, r) {
			return
		}
		session, _ := currentSession(r)
		if session.Role != RoleAdmin {
			writeJSONError(w, http.StatusForbidden, "admin access required")
			return
		}
		var req addServerRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		record := ServerRecord{
			Name:          strings.TrimSpace(req.Name),
			Endpoint:      strings.TrimSpace(req.Endpoint),
			RootKey:       strings.TrimSpace(req.RootKey),
			TLSSkipVerify: req.TLSSkipVerify,
		}
		if err := s.Client.Health(r.Context(), record, record.RootKey); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.requireNodeTelemetryWait(r.Context(), record); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.syncManagedKeysToNode(r.Context(), record); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		stored, err := s.Registry.Upsert(record)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.clearFleetCache()
		writeJSON(w, http.StatusCreated, publicServerRecord(stored))
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleNodeLayout(w http.ResponseWriter, r *http.Request) {
	records, err := s.Registry.PublicList()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	serverIDs := make([]string, 0, len(records))
	for _, record := range records {
		serverIDs = append(serverIDs, record.ID)
	}
	switch r.Method {
	case http.MethodGet:
		if !requireAccessTokenScope(w, r, accessTokenScopeNodesRead) {
			return
		}
		layout, err := s.Layout.Get(serverIDs)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, layout)
	case http.MethodPut:
		if rejectAccessToken(w, r) {
			return
		}
		session, _ := currentSession(r)
		if session.Role != RoleAdmin {
			writeJSONError(w, http.StatusForbidden, "admin access required")
			return
		}
		var layout NodeLayout
		if err := decodeJSONBody(r, &layout); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		stored, err := s.Layout.Update(layout, serverIDs)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, stored)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleServerAction(w http.ResponseWriter, r *http.Request) {
	session, _ := currentSession(r)
	id, action, ok := splitServerAction(r.URL.Path)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	switch {
	case action == "reservations" && r.Method == http.MethodPost:
		if !requireAccessTokenScope(w, r, accessTokenScopeReservationsWrite) {
			return
		}
	case action == "allow" && r.Method == http.MethodPost:
		if !requireAccessTokenScope(w, r, accessTokenScopeAuthorizationsWrite) {
			return
		}
	case action == "revoke" && r.Method == http.MethodPost:
		if !requireAccessTokenScope(w, r, accessTokenScopeResourcesRevoke) {
			return
		}
	case action == "show-key" && r.Method == http.MethodPost:
		if !requireAccessTokenScope(w, r, accessTokenScopeKeysRead) {
			return
		}
	case action == "" && (r.Method == http.MethodPatch || r.Method == http.MethodDelete):
		if rejectAccessToken(w, r) {
			return
		}
	default:
		if rejectAccessToken(w, r) {
			return
		}
	}
	record, found, err := s.Registry.Get(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "server not found")
		return
	}
	if record.Archived && r.Method == http.MethodPost && (action == "reservations" || action == "allow") {
		writeJSONError(w, http.StatusConflict, "node is archived")
		return
	}
	switch {
	case action == "archive" && r.Method == http.MethodPost:
		if session.Role != RoleAdmin {
			writeJSONError(w, http.StatusForbidden, "admin access required")
			return
		}
		var req archiveServerRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		stored, err := s.Registry.SetArchived(id, req.Archived)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !stored.Archived {
			// The node missed key changes while archived.
			s.requestManagedKeySync()
		}
		s.clearFleetCache()
		writeJSON(w, http.StatusOK, publicServerRecord(stored))
	case action == "" && r.Method == http.MethodPatch:
		if session.Role != RoleAdmin {
			writeJSONError(w, http.StatusForbidden, "admin access required")
			return
		}
		var req renameServerRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		stored, err := s.Registry.Rename(id, req.Name)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.clearFleetCache()
		writeJSON(w, http.StatusOK, publicServerRecord(stored))
	case action == "" && r.Method == http.MethodDelete:
		if session.Role != RoleAdmin {
			writeJSONError(w, http.StatusForbidden, "admin access required")
			return
		}
		if err := s.Registry.Delete(id); err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		s.clearFleetCache()
		if err := s.Users.RemoveAllowedNode(id); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "the server was deleted, but removing it from service accounts failed: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
	case action == "reservations" && r.Method == http.MethodPost:
		var args protocol.RegisterArgs
		if err := decodeJSONBody(r, &args); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if args.StartsAt != nil && args.ExpiresAt != nil && !args.ExpiresAt.After(*args.StartsAt) {
			writeJSONError(w, http.StatusBadRequest, "reservation end must be after start")
			return
		}
		args.Name = session.User
		if _, managedClient := s.Client.(ManagedKeyNodeAPI); managedClient {
			key, keyErr := s.Users.FixedKeyForUser(session.User)
			if keyErr != nil {
				writeJSONError(w, http.StatusBadRequest, keyErr.Error())
				return
			}
			if syncErr := s.ensureManagedKeysOnNode(r.Context(), record); syncErr != nil {
				writeJSONError(w, http.StatusServiceUnavailable, syncErr.Error())
				return
			}
			args.UserKeyID = key.ID
		}
		preparedSessionID := ""
		if s.History != nil && args.StartsAt != nil && args.ExpiresAt != nil {
			if client, ok := s.Client.(TelemetryNodeAPI); ok {
				if info, infoErr := client.Info(r.Context(), record); infoErr == nil && info.NodeID != "" && telemetryCapability(info, "reservation_external_session_id") {
					preparedSessionID = "sess_" + randomHex(12)
					args.ExternalSessionID = preparedSessionID
					if prepareErr := s.History.PrepareSession(r.Context(), preparedSessionID, info.NodeID, record.ID, record.Name, session.User,
						args.Purpose, args.StartsAt.UTC(), args.ExpiresAt.UTC(), args.GPUs); prepareErr != nil {
						writeJSONError(w, http.StatusInternalServerError, prepareErr.Error())
						return
					}
				}
			}
		}
		result, err := s.Client.CreateReservation(r.Context(), record, args)
		if err != nil && preparedSessionID != "" && unsupportedExternalSessionError(err) {
			_ = s.History.DropProvisioningSession(r.Context(), preparedSessionID)
			preparedSessionID = ""
			args.ExternalSessionID = ""
			result, err = s.Client.CreateReservation(r.Context(), record, args)
		}
		if err != nil {
			if preparedSessionID != "" {
				_ = s.History.DropProvisioningSession(r.Context(), preparedSessionID)
			}
			if len(args.EvictHolders) > 0 && strings.Contains(err.Error(), `unknown register argument "evict_holders"`) {
				err = errors.New("this node's GPUardian is too old to evict a claim; update it or reserve a later start time")
			}
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if result.TokenID == "" {
			if status, statusErr := s.Client.ShowKeys(r.Context(), record, record.RootKey); statusErr == nil {
				result.TokenID = reservationTokenID(result, status)
			}
		}
		if preparedSessionID != "" && result.GroupID != "" {
			_ = s.History.ConfirmSession(r.Context(), preparedSessionID, result.GroupID, result.ReservationIDs, result.GPUs)
		}
		s.clearFleetCache()
		result.Token = ""
		result.TokenID = ""
		writeJSON(w, http.StatusCreated, result)
	case action == "claim-keys" && r.Method == http.MethodPost:
		writeJSONError(w, http.StatusGone, "claim keys were replaced by the account fixed key")
	case action == "show-key" && r.Method == http.MethodPost:
		var req showKeyRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		tokenID := strings.TrimSpace(req.ID)
		if tokenID == "" {
			writeJSONError(w, http.StatusBadRequest, "id is required")
			return
		}
		status, err := s.Client.ShowKeys(r.Context(), record, record.RootKey)
		if err != nil {
			writeJSONError(w, http.StatusUnauthorized, err.Error())
			return
		}
		token, ok := findToken(status.Tokens, tokenID)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "key not found")
			return
		}
		if session.Role != RoleAdmin && !sameOwner(token.Name, session.User) {
			writeJSONError(w, http.StatusForbidden, "key access denied")
			return
		}
		writeJSON(w, http.StatusOK, model.KeyStatus{
			Now:    status.Now,
			Tokens: []model.TokenView{token},
		})
	case action == "allow" && r.Method == http.MethodPost:
		var args protocol.AllowArgs
		if err := decodeJSONBody(r, &args); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		args.ID = strings.TrimSpace(args.ID)
		args.Mode = strings.TrimSpace(args.Mode)
		args.Owner = strings.TrimSpace(args.Owner)
		// The node runs as root, so an omitted owner would silently mean
		// rootful Podman rather than the user's own rootless store.
		if args.Mode == model.ModePodman && args.Owner == "" {
			writeJSONError(w, http.StatusBadRequest, "podman owner is required")
			return
		}
		if _, managedClient := s.Client.(ManagedKeyNodeAPI); managedClient {
			key, keyErr := s.Users.FixedKeyForUser(session.User)
			if keyErr != nil {
				writeJSONError(w, http.StatusBadRequest, keyErr.Error())
				return
			}
			if syncErr := s.ensureManagedKeysOnNode(r.Context(), record); syncErr != nil {
				writeJSONError(w, http.StatusServiceUnavailable, syncErr.Error())
				return
			}
			args.ID = key.ID
			args.UserKeyID = key.ID
		}
		if session.Role != RoleAdmin && allowArgsHavePrivilegedWildcard(args) {
			writeJSONError(w, http.StatusForbidden, "wildcard authorization requires admin access")
			return
		}
		// The node sees every gateway request as root, so its own check on
		// root rules does not cover web users.
		if session.Role != RoleAdmin && args.Mode == model.ModeUser && strings.EqualFold(strings.TrimSpace(args.User), "root") {
			writeJSONError(w, http.StatusForbidden, "only an admin can add a rule for the root user")
			return
		}
		allowed, err := s.canUseKey(r.Context(), record, session, args.ID)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !allowed {
			writeJSONError(w, http.StatusForbidden, "key access denied")
			return
		}
		result, err := s.Client.Allow(r.Context(), record, args)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.clearFleetCache()
		writeJSON(w, http.StatusCreated, result)
	case action == "revoke" && r.Method == http.MethodPost:
		var args protocol.RevokeArgs
		if err := decodeJSONBody(r, &args); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(args.ID) == "" {
			writeJSONError(w, http.StatusBadRequest, "id is required")
			return
		}
		allowed, err := s.canRevoke(r.Context(), record, session, args.ID)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !allowed {
			writeJSONError(w, http.StatusForbidden, "revoke access denied")
			return
		}
		result, err := s.Client.Revoke(r.Context(), record, args)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.clearFleetCache()
		// The group may be a lease; the node has ended it as revoked.
		s.nudgeLeaseReconciler()
		writeJSON(w, http.StatusOK, result)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// queryIncludes reports whether a comma-separated include parameter names value.
func queryIncludes(r *http.Request, value string) bool {
	for _, raw := range r.URL.Query()["include"] {
		for _, item := range strings.Split(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(item), value) {
				return true
			}
		}
	}
	return false
}

func unsupportedExternalSessionError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "external_session_id") &&
		(strings.Contains(message, "unknown") || strings.Contains(message, "unrecognized") || strings.Contains(message, "unsupported"))
}

func (s *Server) handleFleetSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !requireAccessTokenScope(w, r, accessTokenScopeNodesRead) {
		return
	}
	out, err := s.cachedFleetSnapshot(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	session, _ := currentSession(r)
	out = filterFleetSnapshot(out, session)
	if r.URL.Query().Get("compact") == "1" {
		out = compactFleetSnapshot(out)
	}
	out = s.withLeaseRefs(r.Context(), out)
	writeJSON(w, http.StatusOK, out)
}

// compactFleetSnapshot drops per-node detail the dashboard never reads. The
// input may be the shared cache, so nodes are copied rather than modified.
func compactFleetSnapshot(in fleetSnapshot) fleetSnapshot {
	out := fleetSnapshot{Servers: make([]serverSnapshot, len(in.Servers))}
	for i, item := range in.Servers {
		if item.Snapshot != nil {
			snapshot := *item.Snapshot
			snapshot.Tokens = nil
			snapshot.SoftClaims = nil
			snapshot.Leases = nil
			snapshot.Bypasses = nil
			snapshot.PS = nil
			item.Snapshot = &snapshot
		}
		out.Servers[i] = item
	}
	return out
}

func (s *Server) cachedFleetSnapshot(ctx context.Context) (fleetSnapshot, error) {
	s.fleetCacheMu.Lock()
	now := s.nowTime()
	if s.fleetCacheOK && now.Sub(s.fleetCacheAt) < s.fleetSnapshotCacheTTL() {
		out := s.fleetCache
		s.fleetCacheMu.Unlock()
		return out, nil
	}
	call := s.fleetRefresh
	if call == nil {
		call = &fleetRefreshCall{done: make(chan struct{})}
		s.fleetRefresh = call
		go s.refreshFleetSnapshot(call)
	}
	// Invalidation after a mutation clears fleetCacheOK, so stale data is only
	// served after plain TTL expiry, never in place of a requested refresh.
	stale := s.fleetCache
	haveStale := s.fleetCacheOK && now.Sub(s.fleetCacheAt) < fleetMaxStaleAge
	s.fleetCacheMu.Unlock()

	var staleReady <-chan time.Time
	if haveStale {
		timer := time.NewTimer(fleetStaleWait)
		defer timer.Stop()
		staleReady = timer.C
	}
	select {
	case <-ctx.Done():
		return fleetSnapshot{}, ctx.Err()
	case <-call.done:
		if call.err != nil && haveStale {
			return stale, nil
		}
		return call.result, call.err
	case <-staleReady:
		return stale, nil
	}
}

func (s *Server) refreshFleetSnapshot(call *fleetRefreshCall) {
	refreshCtx, cancel := context.WithTimeout(context.Background(), fleetRefreshTimeout)
	defer cancel()
	out, err := s.fetchFleetSnapshot(refreshCtx)

	s.fleetCacheMu.Lock()
	call.result = out
	call.err = err
	if err == nil {
		s.fleetCache = out
		s.fleetCacheAt = s.nowTime()
		s.fleetCacheOK = true
	}
	s.fleetRefresh = nil
	close(call.done)
	s.fleetCacheMu.Unlock()
}

func (s *Server) fetchFleetSnapshot(ctx context.Context) (fleetSnapshot, error) {
	records, err := s.Registry.List()
	if err != nil {
		return fleetSnapshot{}, err
	}
	out := fleetSnapshot{Servers: make([]serverSnapshot, len(records))}
	if len(records) == 0 {
		return out, nil
	}
	type snapshotJob struct {
		index  int
		record ServerRecord
	}
	jobs := make(chan snapshotJob)
	var wg sync.WaitGroup
	budget := &fleetSnapshotBudget{}
	workers := min(maxFleetWorkers, len(records))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				nodeCtx, cancel := context.WithTimeout(ctx, fleetNodeTimeout)
				snapshot, err := s.Client.Snapshot(nodeCtx, job.record)
				cancel()
				item := serverSnapshot{Server: publicServerRecord(job.record)}
				if err != nil {
					item.Error = boundedFleetError(err)
					// One failed fetch should not blank the node's page.
					if last, ok := s.recentNodeSnapshot(job.record.ID); ok && budget.accept(last.snapshot) == nil {
						item.Online = true
						item.Stale = true
						item.SnapshotAt = last.at
						item.Snapshot = &last.snapshot
					}
				} else if err := budget.accept(snapshot); err != nil {
					item.Error = err.Error()
				} else {
					s.rememberNodeSnapshot(job.record.ID, snapshot)
					if s.History != nil {
						s.reconcileNodeHistory(ctx, job.record.ID, snapshot)
					}
					item.Online = true
					item.Snapshot = &snapshot
				}
				out.Servers[job.index] = item
			}
		}()
	}
	dispatching := true
	for i, record := range records {
		if record.Archived {
			out.Servers[i] = serverSnapshot{Server: publicServerRecord(record)}
			continue
		}
		select {
		case jobs <- snapshotJob{index: i, record: record}:
		case <-ctx.Done():
			dispatching = false
		}
		if !dispatching {
			break
		}
	}
	close(jobs)
	wg.Wait()
	s.pruneNodeSnapshots(records)
	for i, record := range records {
		if out.Servers[i].Server.ID != "" {
			continue
		}
		message := "snapshot unavailable"
		if err := ctx.Err(); err != nil {
			message = err.Error()
		}
		out.Servers[i] = serverSnapshot{Server: publicServerRecord(record), Error: message}
	}
	return out, nil
}

func (s *Server) reconcileNodeHistory(ctx context.Context, serverID string, snapshot model.NodeSnapshot) {
	groups := make([]string, 0, len(snapshot.Reservations))
	for _, reservation := range snapshot.Reservations {
		if reservation.GroupID != "" {
			groups = append(groups, reservation.GroupID)
		}
	}
	sorted := slices.Clone(groups)
	slices.Sort(sorted)
	signature := strings.Join(slices.Compact(sorted), "\x00")
	now := s.nowTime()
	s.reconcileMu.Lock()
	last, seen := s.reconcileSeen[serverID]
	s.reconcileMu.Unlock()
	if seen && last.groups == signature && now.Sub(last.at) < fleetReconcileInterval {
		return
	}
	if err := s.History.ReconcileOpenSessions(ctx, serverID, groups, now); err != nil {
		return
	}
	s.reconcileMu.Lock()
	if s.reconcileSeen == nil {
		s.reconcileSeen = make(map[string]reconcileState)
	}
	s.reconcileSeen[serverID] = reconcileState{groups: signature, at: now}
	s.reconcileMu.Unlock()
}

func (s *Server) rememberNodeSnapshot(id string, snapshot model.NodeSnapshot) {
	s.lastSnapMu.Lock()
	defer s.lastSnapMu.Unlock()
	if s.lastSnap == nil {
		s.lastSnap = make(map[string]lastNodeSnapshot)
	}
	s.lastSnap[id] = lastNodeSnapshot{snapshot: snapshot, at: s.nowTime()}
}

// recentNodeSnapshot returns the node's last good snapshot if it is within
// fleetNodeStaleGrace.
func (s *Server) recentNodeSnapshot(id string) (lastNodeSnapshot, bool) {
	s.lastSnapMu.Lock()
	defer s.lastSnapMu.Unlock()
	last, ok := s.lastSnap[id]
	if !ok || s.nowTime().Sub(last.at) > fleetNodeStaleGrace {
		return lastNodeSnapshot{}, false
	}
	return last, true
}

// pruneNodeSnapshots drops kept snapshots of nodes that were removed or
// archived.
func (s *Server) pruneNodeSnapshots(records []ServerRecord) {
	active := make(map[string]bool, len(records))
	for _, record := range records {
		if !record.Archived {
			active[record.ID] = true
		}
	}
	s.lastSnapMu.Lock()
	defer s.lastSnapMu.Unlock()
	for id := range s.lastSnap {
		if !active[id] {
			delete(s.lastSnap, id)
		}
	}
}

func boundedFleetError(err error) string {
	message := err.Error()
	if len(message) > maxFleetErrorBytes {
		return message[:maxFleetErrorBytes]
	}
	return message
}

func (b *fleetSnapshotBudget) accept(snapshot model.NodeSnapshot) error {
	records, processes, bytes, err := nodeSnapshotCost(snapshot)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.records+records > maxFleetSnapshotRecords ||
		b.processes+processes > maxFleetSnapshotProcesses ||
		b.bytes+bytes > maxFleetSnapshotRetainedSize {
		return errors.New("fleet snapshot budget exceeded")
	}
	b.records += records
	b.processes += processes
	b.bytes += bytes
	return nil
}

func nodeSnapshotCost(snapshot model.NodeSnapshot) (records, processes int, bytes int64, err error) {
	records = len(snapshot.GPUs) + len(snapshot.Tokens) + len(snapshot.Reservations) +
		len(snapshot.Authorizations) + len(snapshot.SoftClaims) + len(snapshot.Leases) +
		len(snapshot.Bypasses) + len(snapshot.PS)
	for _, gpu := range snapshot.GPUs {
		processes += len(gpu.Processes)
	}
	for _, authorization := range snapshot.Authorizations {
		records += len(authorization.Command)
	}
	for _, lease := range snapshot.Leases {
		records += len(lease.Command)
	}
	records += processes
	if records > maxNodeSnapshotRecords {
		return 0, 0, 0, fmt.Errorf("node snapshot exceeds %d records", maxNodeSnapshotRecords)
	}
	if processes > maxNodeSnapshotProcesses {
		return 0, 0, 0, fmt.Errorf("node snapshot exceeds %d processes", maxNodeSnapshotProcesses)
	}

	bytes = 1024 + int64(records)*512
	add := func(values ...string) {
		for _, value := range values {
			bytes += int64(len(value))
		}
	}
	add(snapshot.Hostname)
	for _, gpu := range snapshot.GPUs {
		add(gpu.State)
		for _, process := range gpu.Processes {
			add(process.Name)
		}
	}
	for _, token := range snapshot.Tokens {
		add(token.ID, token.Key, token.KeyStatus, token.Name, token.Mode)
	}
	for _, reservation := range snapshot.Reservations {
		add(reservation.ID, reservation.GroupID, reservation.Holder, reservation.Purpose)
	}
	for _, authorization := range snapshot.Authorizations {
		add(authorization.ID, authorization.TokenID, authorization.Mode, authorization.TokenMode,
			authorization.Holder, authorization.Username, authorization.ContainerID,
			authorization.ContainerPattern, authorization.Namespace)
		add(authorization.Command...)
	}
	for _, claim := range snapshot.SoftClaims {
		add(claim.ID, claim.AuthorizationID, claim.Holder)
	}
	for _, lease := range snapshot.Leases {
		add(lease.ID, lease.Mode, lease.TokenHash, lease.Holder, lease.CgroupPath,
			lease.CgroupRel, lease.ContainerID, lease.Namespace)
		add(lease.Command...)
	}
	for _, bypass := range snapshot.Bypasses {
		add(bypass.ID, bypass.Type, bypass.Command, bypass.Reason)
	}
	for _, row := range snapshot.PS {
		add(row.ID, row.GPU, row.User, row.Command)
	}
	if bytes > maxFleetSnapshotRetainedSize {
		return 0, 0, 0, errors.New("node snapshot retained size is too large")
	}
	return records, processes, bytes, nil
}

func (s *Server) nowTime() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) fleetSnapshotCacheTTL() time.Duration {
	if s.fleetCacheTTL > 0 {
		return s.fleetCacheTTL
	}
	return time.Second
}

// clearFleetCache forces the next fleet read to query the nodes, and tells
// event-stream clients to make that read.
func (s *Server) clearFleetCache() {
	s.fleetCacheMu.Lock()
	s.fleetCacheOK = false
	s.fleetCacheMu.Unlock()
	if s.events != nil {
		s.events.publish()
	}
}

func (s *Server) canRevoke(ctx context.Context, record ServerRecord, session sessionInfo, id string) (bool, error) {
	if session.Role == RoleAdmin {
		return true, nil
	}
	status, err := s.Client.ShowKeys(ctx, record, record.RootKey)
	if err != nil {
		return false, err
	}
	if token, ok := findToken(status.Tokens, id); ok {
		return sameOwner(token.Name, session.User), nil
	}
	if reservation, ok := findReservation(status.Reservations, id); ok {
		return sameOwner(reservation.Holder, session.User), nil
	}
	for _, reservation := range status.Reservations {
		if reservation.GroupID == id {
			return sameOwner(reservation.Holder, session.User), nil
		}
	}
	if authorization, ok := findAuthorization(status.Authorizations, id); ok {
		return sameOwner(authorization.Holder, session.User), nil
	}
	return false, nil
}

func (s *Server) canUseKey(ctx context.Context, record ServerRecord, session sessionInfo, id string) (bool, error) {
	if session.Role == RoleAdmin {
		return true, nil
	}
	status, err := s.Client.ShowKeys(ctx, record, record.RootKey)
	if err != nil {
		return false, err
	}
	token, ok := findToken(status.Tokens, id)
	return ok && sameOwner(token.Name, session.User), nil
}

func filterFleetSnapshot(in fleetSnapshot, session sessionInfo) fleetSnapshot {
	if session.Role == RoleAdmin {
		return in
	}
	out := fleetSnapshot{Servers: make([]serverSnapshot, 0, len(in.Servers))}
	for _, item := range in.Servers {
		filtered := item
		if item.Snapshot != nil {
			snapshot := *item.Snapshot
			snapshot.GPUs = cloneFilteredGPUSnapshots(snapshot.GPUs)
			snapshot.Tokens = filterTokens(snapshot.Tokens, session.User)
			snapshot.Reservations = scrubReservations(snapshot.Reservations, session.User)
			snapshot.Authorizations = filterAuthorizations(snapshot.Authorizations, session.User)
			snapshot.SoftClaims = filterSoftClaims(snapshot.SoftClaims, session.User)
			snapshot.Leases = filterLeases(snapshot.Leases, session.User)
			snapshot.Bypasses = nil
			snapshot.PS = nil
			for i := range snapshot.GPUs {
				if snapshot.GPUs[i].Reservation != nil {
					reservation := *snapshot.GPUs[i].Reservation
					if !sameOwner(reservation.Holder, session.User) {
						reservation.GroupID = ""
					}
					snapshot.GPUs[i].Reservation = &reservation
				}
				if snapshot.GPUs[i].Claim != nil {
					if !sameOwner(snapshot.GPUs[i].Claim.Holder, session.User) {
						snapshot.GPUs[i].Claim = nil
					} else {
						claim := *snapshot.GPUs[i].Claim
						snapshot.GPUs[i].Claim = &claim
					}
				}
			}
			filtered.Snapshot = &snapshot
		}
		out.Servers = append(out.Servers, filtered)
	}
	return out
}

func cloneFilteredGPUSnapshots(gpus []model.GPUSnapshot) []model.GPUSnapshot {
	out := append([]model.GPUSnapshot(nil), gpus...)
	for i := range out {
		out[i].Processes = nil
	}
	return out
}

func filterTokens(tokens []model.TokenView, user string) []model.TokenView {
	out := make([]model.TokenView, 0)
	for _, token := range tokens {
		if sameOwner(token.Name, user) {
			out = append(out, token)
		}
	}
	return out
}

func scrubReservations(reservations []model.ReservationView, user string) []model.ReservationView {
	out := make([]model.ReservationView, 0, len(reservations))
	for _, reservation := range reservations {
		if !sameOwner(reservation.Holder, user) {
			reservation.GroupID = ""
		}
		out = append(out, reservation)
	}
	return out
}

func filterAuthorizations(authorizations []model.AuthorizationView, user string) []model.AuthorizationView {
	out := make([]model.AuthorizationView, 0)
	for _, authorization := range authorizations {
		if sameOwner(authorization.Holder, user) {
			out = append(out, authorization)
		}
	}
	return out
}

func filterSoftClaims(claims []model.SoftClaimView, user string) []model.SoftClaimView {
	out := make([]model.SoftClaimView, 0)
	for _, claim := range claims {
		if sameOwner(claim.Holder, user) {
			out = append(out, claim)
		}
	}
	return out
}

func filterLeases(leases []model.Lease, user string) []model.Lease {
	out := make([]model.Lease, 0)
	for _, lease := range leases {
		if sameOwner(lease.Holder, user) {
			out = append(out, lease)
		}
	}
	return out
}

func findToken(tokens []model.TokenView, id string) (model.TokenView, bool) {
	for _, token := range tokens {
		if token.ID == id {
			return token, true
		}
	}
	return model.TokenView{}, false
}

func reservationTokenID(result model.RegisterResult, status model.KeyStatus) string {
	if result.Token != "" {
		for _, token := range status.Tokens {
			if token.Key == result.Token {
				return token.ID
			}
		}
	}
	reservationIDs := make(map[string]struct{}, len(result.ReservationIDs))
	for _, id := range result.ReservationIDs {
		reservationIDs[id] = struct{}{}
	}
	for _, reservation := range status.Reservations {
		if _, ok := reservationIDs[reservation.ID]; ok && reservation.GroupID != "" {
			return reservation.GroupID
		}
	}
	return ""
}

func findReservation(reservations []model.ReservationView, id string) (model.ReservationView, bool) {
	for _, reservation := range reservations {
		if reservation.ID == id {
			return reservation, true
		}
	}
	return model.ReservationView{}, false
}

func findAuthorization(authorizations []model.AuthorizationView, id string) (model.AuthorizationView, bool) {
	for _, authorization := range authorizations {
		if authorization.ID == id {
			return authorization, true
		}
	}
	return model.AuthorizationView{}, false
}

func sameOwner(left, right string) bool {
	leftName, leftErr := normalizeUsername(left)
	rightName, rightErr := normalizeUsername(right)
	return leftErr == nil && rightErr == nil && leftName == rightName
}

func allowArgsHavePrivilegedWildcard(args protocol.AllowArgs) bool {
	return strings.Contains(args.Namespace, "*") || strings.Contains(args.User, "*")
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	uiDir := s.Cfg.WebUIDir
	clean := filepath.Clean(strings.TrimPrefix(r.URL.Path, "/"))
	if clean == "." {
		clean = "index.html"
	}
	if strings.HasPrefix(clean, "..") {
		writeJSONError(w, http.StatusBadRequest, "invalid path")
		return
	}
	candidate := filepath.Join(uiDir, clean)
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		if strings.HasPrefix(filepath.ToSlash(clean), "assets/") {
			// Vite puts a content hash in every asset name.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		http.ServeFile(w, r, candidate)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, filepath.Join(uiDir, "index.html"))
}

func splitServerAction(rawPath string) (string, string, bool) {
	trimmed := strings.TrimPrefix(rawPath, "/api/servers/")
	if trimmed == rawPath || trimmed == "" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) == 1 {
		return parts[0], "", true
	}
	if len(parts) == 2 {
		return parts[0], parts[1], true
	}
	return "", "", false
}

const maxAPIRequestBytes = 64 << 10

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; img-src 'self' data:; object-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Vary", "Cookie, Authorization")
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxAPIRequestBytes)
			}
			if requestChangesState(r.Method) && !sameOriginRequest(r) {
				writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
				return
			}
			if requestChangesState(r.Method) && requestHasBody(r) && !requestHasJSONContentType(r) {
				writeJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func requestChangesState(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

func requestHasBody(r *http.Request) bool {
	return r.Body != nil && (r.ContentLength != 0 || len(r.TransferEncoding) > 0)
}

func requestHasJSONContentType(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && strings.EqualFold(mediaType, "application/json")
}

func sameOriginRequest(r *http.Request) bool {
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site == "cross-site" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

func decodeJSONBody(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain one JSON value")
		}
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
