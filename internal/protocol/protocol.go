package protocol

import (
	"encoding/json"
	"time"
)

type Request struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Token  string          `json:"token,omitempty"`
	Args   json.RawMessage `json:"args,omitempty"`
}

type Response struct {
	ID     string          `json:"id"`
	Kind   string          `json:"kind"`
	OK     bool            `json:"ok"`
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Data   string          `json:"data,omitempty"`
}

const (
	KindResult = "result"
	KindStdout = "stdout"
	KindStderr = "stderr"
)

type RegisterArgs struct {
	RootKey           string     `json:"root_key"`
	Mode              string     `json:"mode"`
	Name              string     `json:"name"`
	Purpose           string     `json:"purpose,omitempty"`
	ExternalSessionID string     `json:"external_session_id,omitempty"`
	UserKeyID         string     `json:"user_key_id,omitempty"`
	GPUs              []int      `json:"gpus,omitempty"`
	TTL               string     `json:"ttl"`
	StartsAt          *time.Time `json:"starts_at,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	// EvictHolders names the claim holders whose running jobs the caller agrees
	// to stop when the reservation starts now. A claim by anyone else still
	// refuses the reservation. Older daemons reject the field.
	EvictHolders []string `json:"evict_holders,omitempty"`
}

type RunArgs struct {
	Name    string   `json:"name,omitempty"`
	Command []string `json:"command"`
	Workdir string   `json:"workdir,omitempty"`
	Env     []string `json:"env,omitempty"`
}

type DockerAllowArgs struct {
	Container string `json:"container"`
	RunName   string `json:"run_name,omitempty"`
}

// PodmanAllowArgs authorizes a Podman container. Owner is the Linux user whose
// Podman store holds the container: "root" for rootful Podman, another user
// for that user's rootless store. Empty means the caller's own store.
type PodmanAllowArgs struct {
	Container string `json:"container"`
	Owner     string `json:"owner,omitempty"`
	RunName   string `json:"run_name,omitempty"`
}

type K8sAllowArgs struct {
	Namespace string `json:"namespace"`
	RunName   string `json:"run_name,omitempty"`
}

type UserAllowArgs struct {
	User    string `json:"user"`
	RunName string `json:"run_name,omitempty"`
}

type AllowArgs struct {
	ID        string `json:"id"`
	UserKeyID string `json:"user_key_id,omitempty"`
	Mode      string `json:"mode"`
	Container string `json:"container,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	User      string `json:"user,omitempty"`
	Owner     string `json:"owner,omitempty"`
	RunName   string `json:"run_name,omitempty"`
}

type ManagedUserKey struct {
	ID      string `json:"id"`
	Owner   string `json:"owner"`
	Version int64  `json:"version"`
	Hash    string `json:"hash"`
}

type ManagedUserKeySnapshot struct {
	SnapshotID  string           `json:"snapshot_id"`
	AuthorityID string           `json:"authority_id,omitempty"`
	Keys        []ManagedUserKey `json:"keys"`
}

type ManagedUserKeySyncResult struct {
	SnapshotID string `json:"snapshot_id"`
	Applied    int    `json:"applied"`
	Managed    bool   `json:"managed"`
}

type WhoArgs struct {
	GPU int `json:"gpu"`
}

type TokenInfoArgs struct {
	Token string `json:"token"`
}

type BypassAddArgs struct {
	RootKey string `json:"root_key,omitempty"`
	Type    string `json:"type"`
	PID     int    `json:"pid,omitempty"`
	Command string `json:"command,omitempty"`
	UID     int    `json:"uid,omitempty"`
	TTL     string `json:"ttl"`
	Reason  string `json:"reason"`
}

type RevokeArgs struct {
	RootKey string `json:"root_key,omitempty"`
	ID      string `json:"id"`
}

type RootKeyArgs struct {
	RootKey string `json:"root_key"`
}

// Lease requests go from the gateway to a node daemon that advertises the
// lease_v1 capability, over the root-key authenticated node API:
//
//	POST /api/v1/leases            LeaseCreateArgs      -> model.NodeLease
//	POST /api/v1/leases/renew      LeaseRenewArgs       -> model.NodeLease
//	POST /api/v1/leases/end        LeaseEndArgs         -> model.NodeLease
//	POST /api/v1/leases/workloads  LeaseAddWorkloadArgs -> model.LeaseWorkload
//	GET  /api/v1/leases                                 -> model.NodeLeaseList
//
// A failed lease request answers with a LeaseError body. The gateway assigns
// LeaseID, and the daemon deduplicates on it: a repeated create with a known
// LeaseID returns that lease instead of taking more GPUs.
type LeaseCreateArgs struct {
	LeaseID    string              `json:"lease_id"`
	Holder     string              `json:"holder"`
	GPUCount   int                 `json:"gpu_count"`
	GPUModel   string              `json:"gpu_model,omitempty"`
	TTLSeconds int                 `json:"ttl_seconds"`
	Purpose    string              `json:"purpose"`
	Workloads  []LeaseWorkloadSpec `json:"workloads,omitempty"`
}

// LeaseWorkloadSpec names a container a lease authorizes. Runtime is
// model.ModeDocker or model.ModePodman. Owner is set only for a rootless
// Podman container, which must exist when it is added.
type LeaseWorkloadSpec struct {
	Runtime   string `json:"runtime"`
	Container string `json:"container"`
	Owner     string `json:"owner,omitempty"`
}

type LeaseAddWorkloadArgs struct {
	LeaseID string `json:"lease_id"`
	LeaseWorkloadSpec
}

type LeaseRenewArgs struct {
	LeaseID    string `json:"lease_id"`
	TTLSeconds int    `json:"ttl_seconds"`
}

// LeaseEndArgs ends a lease. Reason is model.LeaseEndReleased or
// model.LeaseEndRevoked. Ending a lease that already ended returns it as it is.
type LeaseEndArgs struct {
	LeaseID string `json:"lease_id"`
	Reason  string `json:"reason"`
}

const (
	LeaseCodeInvalidRequest    = "invalid_request"
	LeaseCodeInsufficientGPUs  = "insufficient_gpus"
	LeaseCodeLeaseNotFound     = "lease_not_found"
	LeaseCodeLeaseEnded        = "lease_ended"
	LeaseCodeWorkloadLimit     = "workload_limit"
	LeaseCodeContainerNotFound = "container_not_found"
	LeaseCodeLookupBusy        = "lookup_busy"
)

// LeaseError is the body of a failed lease request. The HTTP status is 400
// for invalid_request, 404 for lease_not_found, 409 for insufficient_gpus and
// workload_limit, 410 for lease_ended, 422 for container_not_found, and 503
// for lookup_busy, which also sets a Retry-After header.
type LeaseError struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	// Set with insufficient_gpus.
	Requested  int        `json:"requested,omitempty"`
	Free       int        `json:"free,omitempty"`
	NextFreeAt *time.Time `json:"next_free_at,omitempty"`
	// Set with lease_ended.
	State     string `json:"state,omitempty"`
	EndReason string `json:"end_reason,omitempty"`
}
