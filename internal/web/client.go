package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
	"gpuardian/internal/telemetry"
)

const (
	defaultNodeResponseLimit      = 1 << 20
	defaultNodeErrorResponseLimit = 64 << 10
	maxGenericNodeJSONTokens      = 64 << 10
	maxNodeConnectionsPerHost     = 32
)

var (
	errNodeRedirect        = errors.New("node redirects are not allowed")
	defaultNodeHTTPClients = newNodeHTTPClients()
)

type NodeClient struct {
	Timeout            time.Duration
	AllowInsecureNodes bool

	clients            *nodeHTTPClients
	responseLimit      int64
	errorResponseLimit int64
}

type nodeHTTPClients struct {
	secure   *http.Client
	insecure *http.Client
}

type NodeAPI interface {
	Health(ctx context.Context, server ServerRecord, rootKey string) error
	Snapshot(ctx context.Context, server ServerRecord) (model.NodeSnapshot, error)
	CreateReservation(ctx context.Context, server ServerRecord, args protocol.RegisterArgs) (model.RegisterResult, error)
	CreateClaimKey(ctx context.Context, server ServerRecord, args protocol.RegisterArgs) (model.RegisterResult, error)
	ShowKeys(ctx context.Context, server ServerRecord, rootKey string) (model.KeyStatus, error)
	Allow(ctx context.Context, server ServerRecord, args protocol.AllowArgs) (model.AllowResult, error)
	Revoke(ctx context.Context, server ServerRecord, args protocol.RevokeArgs) (map[string]string, error)
	CreateLease(ctx context.Context, server ServerRecord, args protocol.LeaseCreateArgs) (model.NodeLease, error)
	RenewLease(ctx context.Context, server ServerRecord, args protocol.LeaseRenewArgs) (model.NodeLease, error)
	EndLease(ctx context.Context, server ServerRecord, args protocol.LeaseEndArgs) (model.NodeLease, error)
	AddLeaseWorkload(ctx context.Context, server ServerRecord, args protocol.LeaseAddWorkloadArgs) (model.LeaseWorkload, error)
	ListLeases(ctx context.Context, server ServerRecord) (model.NodeLeaseList, error)
}

// TelemetryNodeAPI reads a node's telemetry stream. With wait > 0 the node
// holds an empty page open until an event arrives or wait elapses.
type TelemetryNodeAPI interface {
	Info(ctx context.Context, server ServerRecord) (telemetry.Info, error)
	Telemetry(ctx context.Context, server ServerRecord, cursor string, limit int, wait time.Duration) (telemetry.Page, error)
}

type ManagedKeyNodeAPI interface {
	SyncManagedUserKeys(ctx context.Context, server ServerRecord, snapshot protocol.ManagedUserKeySnapshot) (protocol.ManagedUserKeySyncResult, error)
}

// NodeStatusError is a node's non-2xx answer. Lease is set when the body is a
// protocol.LeaseError, and RetryAfter when the node sent a Retry-After header.
type NodeStatusError struct {
	Server     string
	Status     int
	Message    string
	RetryAfter time.Duration
	Lease      *protocol.LeaseError
}

func (e *NodeStatusError) Error() string { return fmt.Sprintf("node %s: %s", e.Server, e.Message) }

// nodeNotReachedError marks a failure before the node received the whole
// request: the endpoint was unusable, the connection was refused, or the
// request was not fully written. The node cannot have acted on it.
type nodeNotReachedError struct{ err error }

func (e *nodeNotReachedError) Error() string { return e.err.Error() }
func (e *nodeNotReachedError) Unwrap() error { return e.err }

// NodeNotReached reports whether err happened before the node got the request.
// A request that was sent and then timed out or lost its connection is not
// "not reached": the node may have acted on it.
func NodeNotReached(err error) bool {
	var notReached *nodeNotReachedError
	return errors.As(err, &notReached)
}

type TelemetryGapError struct {
	Gap telemetry.CursorGap
}

func (e *TelemetryGapError) Error() string { return e.Gap.Error() }

func (c NodeClient) Health(ctx context.Context, server ServerRecord, rootKey string) error {
	var out map[string]bool
	return c.call(ctx, server, rootKey, http.MethodGet, "/healthz", nil, &out)
}

func (c NodeClient) Snapshot(ctx context.Context, server ServerRecord) (model.NodeSnapshot, error) {
	var snapshot boundedNodeSnapshot
	err := c.call(ctx, server, server.RootKey, http.MethodGet, "/api/v1/snapshot", nil, &snapshot)
	return model.NodeSnapshot(snapshot), err
}

func (c NodeClient) Info(ctx context.Context, server ServerRecord) (telemetry.Info, error) {
	var info telemetry.Info
	err := c.call(ctx, server, server.RootKey, http.MethodGet, "/api/v1/info", nil, &info)
	return info, err
}

func (c NodeClient) Telemetry(ctx context.Context, server ServerRecord, cursor string, limit int, wait time.Duration) (telemetry.Page, error) {
	endpoint, err := joinURL(server.Endpoint, "/api/v1/telemetry", c.AllowInsecureNodes)
	if err != nil {
		return telemetry.Page{}, err
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return telemetry.Page{}, err
	}
	query := parsed.Query()
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	if limit > 0 {
		query.Set("limit", fmt.Sprintf("%d", limit))
	}
	if wait > 0 {
		query.Set("wait", wait.String())
	}
	parsed.RawQuery = query.Encode()
	requestCtx, cancel := context.WithTimeout(ctx, c.timeout()+wait)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return telemetry.Page{}, err
	}
	req.Header.Set("Authorization", "Bearer "+server.RootKey)
	clients := c.httpClients()
	client := clients.secure
	if server.TLSSkipVerify {
		client = clients.insecure
	}
	resp, err := client.Do(req)
	if err != nil {
		return telemetry.Page{}, err
	}
	defer resp.Body.Close()
	data, err := readLimitedNodeBody(resp.Body, c.successLimit())
	if err != nil {
		return telemetry.Page{}, err
	}
	if resp.StatusCode == http.StatusGone {
		var gap telemetry.CursorGap
		if err := json.Unmarshal(data, &gap); err != nil {
			return telemetry.Page{}, err
		}
		return telemetry.Page{}, &TelemetryGapError{Gap: gap}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var body struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &body)
		if body.Error == "" {
			body.Error = resp.Status
		}
		return telemetry.Page{}, fmt.Errorf("node %s: %s", server.Name, body.Error)
	}
	if err := validateGenericNodeJSON(data); err != nil {
		return telemetry.Page{}, err
	}
	var page telemetry.Page
	if err := json.Unmarshal(data, &page); err != nil {
		return telemetry.Page{}, err
	}
	return page, nil
}

type boundedNodeSnapshot model.NodeSnapshot

func (s *boundedNodeSnapshot) UnmarshalJSON(data []byte) error {
	if err := validateNodeSnapshotJSON(data); err != nil {
		return err
	}
	type plainNodeSnapshot model.NodeSnapshot
	var snapshot plainNodeSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return err
	}
	*s = boundedNodeSnapshot(snapshot)
	return nil
}

func (*boundedNodeSnapshot) boundedNodeResponse() {}

type boundedKeyStatus model.KeyStatus

func (s *boundedKeyStatus) UnmarshalJSON(data []byte) error {
	if err := validateNodeKeyStatusJSON(data); err != nil {
		return err
	}
	type plainKeyStatus model.KeyStatus
	var status plainKeyStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return err
	}
	*s = boundedKeyStatus(status)
	return nil
}

func (*boundedKeyStatus) boundedNodeResponse() {}

type boundedNodeResponse interface {
	boundedNodeResponse()
}

type snapshotJSONObject int

const (
	snapshotObjectOther snapshotJSONObject = iota
	snapshotObjectTop
	snapshotObjectGPU
	snapshotObjectAuthorization
	snapshotObjectLease
	maxNodeSnapshotJSONDepth = 64
)

type snapshotJSONValidator struct {
	decoder   *json.Decoder
	kind      string
	records   int
	processes int
	depth     int
}

func validateNodeSnapshotJSON(data []byte) error {
	return validateNodeRecordJSON(data, "node snapshot")
}

func validateNodeKeyStatusJSON(data []byte) error {
	return validateNodeRecordJSON(data, "node key status")
}

func validateNodeRecordJSON(data []byte, kind string) error {
	validator := snapshotJSONValidator{decoder: json.NewDecoder(bytes.NewReader(data)), kind: kind}
	validator.decoder.UseNumber()
	token, err := validator.decoder.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return fmt.Errorf("%s must be a JSON object", kind)
	}
	if err := validator.consumeObject(snapshotObjectTop); err != nil {
		return err
	}
	if _, err := validator.decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("%s must contain one JSON value", kind)
		}
		return err
	}
	return nil
}

func (v *snapshotJSONValidator) consumeObject(scope snapshotJSONObject) error {
	if err := v.enterContainer(); err != nil {
		return err
	}
	defer v.leaveContainer()
	for v.decoder.More() {
		token, err := v.decoder.Token()
		if err != nil {
			return err
		}
		field, ok := token.(string)
		if !ok {
			return fmt.Errorf("%s object field must be a string", v.kind)
		}
		for i := range len(field) {
			if field[i] >= 0x80 {
				return fmt.Errorf("%s field names must be ASCII", v.kind)
			}
		}
		if err := v.consumeValue(scope, strings.ToLower(field), snapshotObjectOther); err != nil {
			return err
		}
	}
	_, err := v.decoder.Token()
	return err
}

func (v *snapshotJSONValidator) consumeValue(parent snapshotJSONObject, field string, objectScope snapshotJSONObject) error {
	token, err := v.decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		return v.consumeObject(objectScope)
	case '[':
		return v.consumeArray(parent, field)
	default:
		return fmt.Errorf("unexpected JSON delimiter in %s", v.kind)
	}
}

func (v *snapshotJSONValidator) consumeArray(parent snapshotJSONObject, field string) error {
	if err := v.enterContainer(); err != nil {
		return err
	}
	defer v.leaveContainer()
	elementScope := snapshotObjectOther
	countRecords := false
	countProcesses := false
	if parent == snapshotObjectTop {
		switch field {
		case "gpus":
			countRecords = true
			elementScope = snapshotObjectGPU
		case "tokens", "reservations", "soft_claims", "bypasses", "ps":
			countRecords = true
		case "authorizations":
			countRecords = true
			elementScope = snapshotObjectAuthorization
		case "leases":
			countRecords = true
			elementScope = snapshotObjectLease
		}
	} else if parent == snapshotObjectGPU && field == "processes" {
		countRecords = true
		countProcesses = true
	} else if (parent == snapshotObjectAuthorization || parent == snapshotObjectLease) && field == "command" {
		countRecords = true
	}
	for v.decoder.More() {
		if countProcesses {
			v.processes++
			if v.processes > maxNodeSnapshotProcesses {
				return fmt.Errorf("%s exceeds %d processes", v.kind, maxNodeSnapshotProcesses)
			}
		}
		if countRecords {
			v.records++
			if v.records > maxNodeSnapshotRecords {
				return fmt.Errorf("%s exceeds %d records", v.kind, maxNodeSnapshotRecords)
			}
		}
		if err := v.consumeValue(snapshotObjectOther, "", elementScope); err != nil {
			return err
		}
	}
	_, err := v.decoder.Token()
	return err
}

func (v *snapshotJSONValidator) enterContainer() error {
	v.depth++
	if v.depth > maxNodeSnapshotJSONDepth {
		return fmt.Errorf("%s exceeds JSON nesting depth %d", v.kind, maxNodeSnapshotJSONDepth)
	}
	return nil
}

func (v *snapshotJSONValidator) leaveContainer() {
	v.depth--
}

func (c NodeClient) CreateReservation(ctx context.Context, server ServerRecord, args protocol.RegisterArgs) (model.RegisterResult, error) {
	var result model.RegisterResult
	err := c.call(ctx, server, server.RootKey, http.MethodPost, "/api/v1/reservations", args, &result)
	return result, err
}

func (c NodeClient) SyncManagedUserKeys(ctx context.Context, server ServerRecord, snapshot protocol.ManagedUserKeySnapshot) (protocol.ManagedUserKeySyncResult, error) {
	var result protocol.ManagedUserKeySyncResult
	err := c.call(ctx, server, server.RootKey, http.MethodPut, "/api/v1/user-keys/sync", snapshot, &result)
	return result, err
}

func (c NodeClient) CreateClaimKey(ctx context.Context, server ServerRecord, args protocol.RegisterArgs) (model.RegisterResult, error) {
	var result model.RegisterResult
	err := c.call(ctx, server, server.RootKey, http.MethodPost, "/api/v1/claim-keys", args, &result)
	return result, err
}

func (c NodeClient) ShowKeys(ctx context.Context, server ServerRecord, rootKey string) (model.KeyStatus, error) {
	var status boundedKeyStatus
	err := c.call(ctx, server, rootKey, http.MethodPost, "/api/v1/show-keys", nil, &status)
	return model.KeyStatus(status), err
}

func (c NodeClient) Allow(ctx context.Context, server ServerRecord, args protocol.AllowArgs) (model.AllowResult, error) {
	var result model.AllowResult
	err := c.call(ctx, server, server.RootKey, http.MethodPost, "/api/v1/allow", args, &result)
	return result, err
}

func (c NodeClient) Revoke(ctx context.Context, server ServerRecord, args protocol.RevokeArgs) (map[string]string, error) {
	var result map[string]string
	err := c.call(ctx, server, server.RootKey, http.MethodPost, "/api/v1/revoke", args, &result)
	return result, err
}

// leaseCreateTimeout bounds POST /api/v1/leases. The gateway answers 202 when
// it passes, which keeps the whole request inside InferenceNX's 10 s timeout.
const leaseCreateTimeout = 8 * time.Second

func (c NodeClient) CreateLease(ctx context.Context, server ServerRecord, args protocol.LeaseCreateArgs) (model.NodeLease, error) {
	var lease model.NodeLease
	err := c.callWithTimeout(ctx, leaseCreateTimeout, server, server.RootKey, http.MethodPost, "/api/v1/leases", args, &lease)
	return lease, err
}

func (c NodeClient) RenewLease(ctx context.Context, server ServerRecord, args protocol.LeaseRenewArgs) (model.NodeLease, error) {
	var lease model.NodeLease
	err := c.call(ctx, server, server.RootKey, http.MethodPost, "/api/v1/leases/renew", args, &lease)
	return lease, err
}

func (c NodeClient) EndLease(ctx context.Context, server ServerRecord, args protocol.LeaseEndArgs) (model.NodeLease, error) {
	var lease model.NodeLease
	err := c.call(ctx, server, server.RootKey, http.MethodPost, "/api/v1/leases/end", args, &lease)
	return lease, err
}

func (c NodeClient) AddLeaseWorkload(ctx context.Context, server ServerRecord, args protocol.LeaseAddWorkloadArgs) (model.LeaseWorkload, error) {
	var workload model.LeaseWorkload
	err := c.call(ctx, server, server.RootKey, http.MethodPost, "/api/v1/leases/workloads", args, &workload)
	return workload, err
}

func (c NodeClient) ListLeases(ctx context.Context, server ServerRecord) (model.NodeLeaseList, error) {
	var list model.NodeLeaseList
	err := c.call(ctx, server, server.RootKey, http.MethodGet, "/api/v1/leases", nil, &list)
	return list, err
}

func (c NodeClient) call(ctx context.Context, server ServerRecord, rootKey, method, apiPath string, body any, out any) error {
	return c.callWithTimeout(ctx, c.timeout(), server, rootKey, method, apiPath, body, out)
}

func (c NodeClient) callWithTimeout(ctx context.Context, timeout time.Duration, server ServerRecord, rootKey, method, apiPath string, body any, out any) error {
	endpoint, err := joinURL(server.Endpoint, apiPath, c.AllowInsecureNodes)
	if err != nil {
		return &nodeNotReachedError{err}
	}
	var payload *bytes.Reader
	if body == nil {
		payload = bytes.NewReader(nil)
	} else {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(data)
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	trace := &nodeCallTrace{start: time.Now()}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(requestCtx, trace.clientTrace()), method, endpoint, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+rootKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	clients := c.httpClients()
	client := clients.secure
	if server.TLSSkipVerify {
		client = clients.insecure
	}
	resp, err := client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if trace.requestNotSent() {
			return &nodeNotReachedError{trace.annotate(err)}
		}
		return trace.annotate(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, err := readLimitedNodeBody(resp.Body, c.errorLimit())
		if err != nil {
			return fmt.Errorf("node %s: %w", server.Name, err)
		}
		return nodeStatusError(server, resp, data)
	}
	data, err := readLimitedNodeBody(resp.Body, c.successLimit())
	if err != nil {
		return fmt.Errorf("node %s: %w", server.Name, trace.annotate(err))
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if _, bounded := out.(boundedNodeResponse); !bounded {
		if err := validateGenericNodeJSON(data); err != nil {
			return fmt.Errorf("node %s: %w", server.Name, err)
		}
	}
	return json.Unmarshal(data, out)
}

func nodeStatusError(server ServerRecord, resp *http.Response, data []byte) *NodeStatusError {
	var errBody struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(data, &errBody)
	if errBody.Error == "" {
		errBody.Error = resp.Status
	}
	result := &NodeStatusError{Server: server.Name, Status: resp.StatusCode, Message: errBody.Error}
	if seconds, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && seconds > 0 {
		result.RetryAfter = time.Duration(seconds) * time.Second
	}
	if errBody.Code != "" {
		var leaseErr protocol.LeaseError
		if err := json.Unmarshal(data, &leaseErr); err == nil {
			result.Lease = &leaseErr
		}
	}
	return result
}

// nodeCallTrace records how far a node request got, so a timeout can say
// whether the node was unreachable, silent, or slow to finish its reply.
type nodeCallTrace struct {
	start time.Time

	mu        sync.Mutex
	gotConn   bool
	reused    bool
	idle      time.Duration
	wrote     time.Duration
	wroteOK   bool
	wroteErr  error
	firstByte time.Duration
	gotByte   bool
}

func (t *nodeCallTrace) clientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.gotConn, t.reused, t.idle = true, info.Reused, info.IdleTime
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.wrote, t.wroteOK, t.wroteErr = time.Since(t.start), true, info.Err
		},
		GotFirstResponseByte: func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.firstByte, t.gotByte = time.Since(t.start), true
		},
	}
}

// requestNotSent reports whether the request never left whole: no connection,
// or the write failed.
func (t *nodeCallTrace) requestNotSent() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.wroteOK || t.wroteErr != nil
}

// annotate adds the stage a timed-out request reached to err.
func (t *nodeCallTrace) annotate(err error) error {
	if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	conn := "a new connection"
	if t.reused {
		conn = fmt.Sprintf("a connection reused after %s idle", t.idle.Round(time.Second))
	}
	var stage string
	switch {
	case !t.gotConn:
		stage = "could not connect to the node"
	case !t.wroteOK:
		stage = "connected on " + conn + " but the request was not sent"
	case !t.gotByte:
		stage = fmt.Sprintf("request sent at %s on %s; the node sent nothing back", t.wrote.Round(time.Millisecond), conn)
	default:
		stage = fmt.Sprintf("the node started replying at %s but did not finish", t.firstByte.Round(time.Millisecond))
	}
	return fmt.Errorf("%w (%s)", err, stage)
}

func validateGenericNodeJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	tokens := 0
	depth := 0
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		tokens++
		if tokens > maxGenericNodeJSONTokens {
			return fmt.Errorf("node response exceeds %d JSON tokens", maxGenericNodeJSONTokens)
		}
		delim, ok := token.(json.Delim)
		if !ok {
			continue
		}
		switch delim {
		case '{', '[':
			depth++
			if depth > maxNodeSnapshotJSONDepth {
				return fmt.Errorf("node response exceeds JSON nesting depth %d", maxNodeSnapshotJSONDepth)
			}
		case '}', ']':
			depth--
		}
	}
}

func (c NodeClient) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return 4 * time.Second
}

func (c NodeClient) httpClients() *nodeHTTPClients {
	if c.clients != nil {
		return c.clients
	}
	return defaultNodeHTTPClients
}

func (c NodeClient) successLimit() int64 {
	if c.responseLimit > 0 {
		return c.responseLimit
	}
	return defaultNodeResponseLimit
}

func (c NodeClient) errorLimit() int64 {
	if c.errorResponseLimit > 0 {
		return c.errorResponseLimit
	}
	return defaultNodeErrorResponseLimit
}

func newNodeHTTPClients() *nodeHTTPClients {
	secureTransport := http.DefaultTransport.(*http.Transport).Clone()
	secureTransport.Proxy = nil
	secureTransport.MaxIdleConns = maxServerRecords
	secureTransport.MaxIdleConnsPerHost = maxNodeConnectionsPerHost
	secureTransport.MaxConnsPerHost = maxNodeConnectionsPerHost
	secureTransport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	insecureTransport := http.DefaultTransport.(*http.Transport).Clone()
	insecureTransport.Proxy = nil
	insecureTransport.MaxIdleConns = maxServerRecords
	insecureTransport.MaxIdleConnsPerHost = maxNodeConnectionsPerHost
	insecureTransport.MaxConnsPerHost = maxNodeConnectionsPerHost
	insecureTransport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true} //nolint:gosec
	return &nodeHTTPClients{
		secure: &http.Client{
			Transport:     secureTransport,
			CheckRedirect: rejectNodeRedirect,
		},
		insecure: &http.Client{
			Transport:     insecureTransport,
			CheckRedirect: rejectNodeRedirect,
		},
	}
}

func (c *nodeHTTPClients) closeIdleConnections() {
	c.secure.CloseIdleConnections()
	c.insecure.CloseIdleConnections()
}

func rejectNodeRedirect(_ *http.Request, _ []*http.Request) error {
	return errNodeRedirect
}

func readLimitedNodeBody(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes", limit)
	}
	return data, nil
}

func joinURL(base, apiPath string, allowInsecureNodes bool) (string, error) {
	parsed, err := parseNodeEndpoint(base)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "https" && !allowInsecureNodes {
		return "", errors.New("plaintext HTTP node endpoints are disabled; use HTTPS or set GPUARDIAN_WEB_ALLOW_INSECURE_NODES=1")
	}
	parsed.Path = path.Join(parsed.Path, apiPath)
	return parsed.String(), nil
}

func parseNodeEndpoint(base string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("node endpoint scheme must be http or https")
	}
	if parsed.Host == "" {
		return nil, errors.New("node endpoint host is required")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("node endpoint must not contain credentials, a query, or a fragment")
	}
	return parsed, nil
}
