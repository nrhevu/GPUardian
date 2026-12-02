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
