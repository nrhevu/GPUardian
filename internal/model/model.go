package model

import "time"

const (
	ModeBare   = "bare"
	ModeDocker = "docker"
	ModeK8s    = "k8s"
	ModePodman = "podman"
	ModeUser   = "user"

	TokenModeReserved = "reserved"
	TokenModeClaimed  = "claimed"
	TokenModeManaged  = "managed"

	TokenKeyStatusStored    = "stored"
	TokenKeyStatusNotStored = "not_stored"

	BypassPID     = "pid"
	BypassCommand = "command"
)

type GPUProcess struct {
	GPU             int    `json:"gpu"`
	PID             int    `json:"pid"`
	Name            string `json:"name,omitempty"`
	MemBytes        uint64 `json:"mem_bytes,omitempty"`
	MemBytesUnknown bool   `json:"mem_bytes_unknown,omitempty"`
}

type GPUMetric struct {
	GPU              int      `json:"gpu"`
	MemoryUsedBytes  *uint64  `json:"memory_used_bytes,omitempty"`
	MemoryTotalBytes *uint64  `json:"memory_total_bytes,omitempty"`
	UtilizationPct   *float64 `json:"utilization_percent,omitempty"`
}

type ProcInfo struct {
	PID         int
	StartTime   uint64
	UID         int
	Username    string
	Cmdline     []string
	CommandPath string
	Cgroup      string
	// ContainerID is a Docker or Kubernetes container ID. Podman containers
	// are reported in Podman instead, so Docker and Kubernetes scopes can
	// never match a cgroup that a rootless user named.
	ContainerID string
	Podman      PodmanScope
	StderrPath  string
}

// PodmanScope is the Podman container a process runs in, as read from its
// cgroup. ID is empty when the process is not in a Podman container. OwnerUID
// is the UID whose Podman store owns the container: 0 for rootful Podman, the
// systemd user manager's UID for rootless Podman. Cgroup is the container's
// cgroup path. The cgroup is only a claim until Podman confirms it.
type PodmanScope struct {
	ID       string
	OwnerUID int
	Cgroup   string
}

type Token struct {
	ID        string    `json:"id"`
	Hash      string    `json:"hash"`
	Secret    string    `json:"secret,omitempty"`
	Name      string    `json:"name"`
	Mode      string    `json:"mode"`
	Version   int64     `json:"version,omitempty"`
	Managed   bool      `json:"managed,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	Revoked   bool      `json:"revoked,omitempty"`
}

type Reservation struct {
	ID                string    `json:"id"`
	GroupID           string    `json:"group_id,omitempty"`
	ExternalSessionID string    `json:"external_session_id,omitempty"`
	LeaseID           string    `json:"lease_id,omitempty"`
	GPU               int       `json:"gpu"`
	TokenHash         string    `json:"token_hash"`
	Holder            string    `json:"holder"`
	Purpose           string    `json:"purpose,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	StartsAt          time.Time `json:"starts_at,omitempty"`
	ExpiresAt         time.Time `json:"expires_at"`
	Active            bool      `json:"active"`
	Revoked           bool      `json:"revoked,omitempty"`
}

func ReservationStartsAt(reservation Reservation) time.Time {
	if !reservation.StartsAt.IsZero() {
		return reservation.StartsAt
	}
	return reservation.CreatedAt
}

func ReservationActiveAt(reservation Reservation, now time.Time) bool {
	return reservation.Active &&
		!reservation.Revoked &&
		!now.Before(ReservationStartsAt(reservation)) &&
		now.Before(reservation.ExpiresAt)
}

func ReservationOverlaps(reservation Reservation, startsAt, expiresAt time.Time) bool {
	if !reservation.Active || reservation.Revoked {
		return false
	}
	return ReservationStartsAt(reservation).Before(expiresAt) && startsAt.Before(reservation.ExpiresAt)
}

type Authorization struct {
	ID               string    `json:"id"`
	Mode             string    `json:"mode"`
	TokenHash        string    `json:"token_hash"`
	TokenMode        string    `json:"token_mode"`
	TokenVersion     int64     `json:"token_version,omitempty"`
	Holder           string    `json:"holder"`
	RunName          string    `json:"run_name,omitempty"`
	UID              int       `json:"uid,omitempty"`
	GID              int       `json:"gid,omitempty"`
	Username         string    `json:"username,omitempty"`
	Command          []string  `json:"command,omitempty"`
	RootPID          int       `json:"root_pid,omitempty"`
	CgroupPath       string    `json:"cgroup_path,omitempty"`
	CgroupRel        string    `json:"cgroup_rel,omitempty"`
	ContainerID      string    `json:"container_id,omitempty"`
	ContainerPattern string    `json:"container_pattern,omitempty"`
	Namespace        string    `json:"namespace,omitempty"`
	LeaseID          string    `json:"lease_id,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	ExpiresAt        time.Time `json:"expires_at,omitempty"`
	Active           bool      `json:"active"`
	Revoked          bool      `json:"revoked,omitempty"`
}

type SoftClaim struct {
	ID                 string    `json:"id"`
	GPU                int       `json:"gpu"`
	TokenHash          string    `json:"token_hash"`
	AuthorizationID    string    `json:"authorization_id"`
	Holder             string    `json:"holder"`
	RuntimeContainerID string    `json:"runtime_container_id,omitempty"`
	RuntimeCgroup      string    `json:"runtime_cgroup,omitempty"`
	RuntimePID         int       `json:"runtime_pid,omitempty"`
	RuntimeStartTime   uint64    `json:"runtime_start_time,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type Lease struct {
	ID          string    `json:"id"`
	GPU         int       `json:"gpu"`
	Mode        string    `json:"mode"`
	TokenHash   string    `json:"token_hash"`
	Holder      string    `json:"holder"`
	UID         int       `json:"uid"`
	GID         int       `json:"gid"`
	Command     []string  `json:"command,omitempty"`
	RootPID     int       `json:"root_pid,omitempty"`
	CgroupPath  string    `json:"cgroup_path,omitempty"`
	CgroupRel   string    `json:"cgroup_rel,omitempty"`
	ContainerID string    `json:"container_id,omitempty"`
	Namespace   string    `json:"namespace,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	Active      bool      `json:"active"`
}

type BypassRule struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	PID       int       `json:"pid,omitempty"`
	StartTime uint64    `json:"start_time,omitempty"`
	BootID    string    `json:"boot_id,omitempty"`
	Command   string    `json:"command,omitempty"`
	UID       int       `json:"uid,omitempty"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Revoked   bool      `json:"revoked,omitempty"`
}

type AuditEvent struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"`
	Message string    `json:"message"`
	GPU     int       `json:"gpu,omitempty"`
	PID     int       `json:"pid,omitempty"`
	LeaseID string    `json:"lease_id,omitempty"`
	User    string    `json:"user,omitempty"`
}

type State struct {
	ManagedKeys         bool            `json:"managed_keys,omitempty"`
	KeySnapshotID       string          `json:"key_snapshot_id,omitempty"`
	ManagedKeyAuthority string          `json:"managed_key_authority,omitempty"`
	Tokens              []Token         `json:"tokens"`
	Reservations        []Reservation   `json:"reservations,omitempty"`
	Authorizations      []Authorization `json:"authorizations,omitempty"`
	SoftClaims          []SoftClaim     `json:"soft_claims,omitempty"`
	Leases              []Lease         `json:"leases,omitempty"`
	Bypasses            []BypassRule    `json:"bypasses"`
	Audit               []AuditEvent    `json:"audit"`
}

type Status struct {
	Now            time.Time           `json:"now"`
	Tokens         []TokenView         `json:"tokens,omitempty"`
	Reservations   []ReservationView   `json:"reservations,omitempty"`
	Authorizations []AuthorizationView `json:"authorizations,omitempty"`
	SoftClaims     []SoftClaimView     `json:"soft_claims,omitempty"`
	Leases         []Lease             `json:"leases,omitempty"`
	Bypasses       []BypassRule        `json:"bypasses,omitempty"`
}

type GPUSnapshot struct {
	ID               int              `json:"id"`
	Vendor           string           `json:"vendor,omitempty"`
	Model            string           `json:"model,omitempty"`
	UUID             string           `json:"uuid,omitempty"`
	PCIBusID         string           `json:"pci_bus_id,omitempty"`
	RenderNode       string           `json:"render_node,omitempty"`
	NUMANode         *int             `json:"numa_node,omitempty"`
	State            string           `json:"state"`
	MemoryUsedBytes  *uint64          `json:"memory_used_bytes,omitempty"`
	MemoryTotalBytes *uint64          `json:"memory_total_bytes,omitempty"`
	UtilizationPct   *float64         `json:"utilization_percent,omitempty"`
	Processes        []GPUProcess     `json:"processes,omitempty"`
	Reservation      *ReservationView `json:"reservation,omitempty"`
	Claim            *SoftClaimView   `json:"claim,omitempty"`
}

type NodeSnapshot struct {
	Now            time.Time           `json:"now"`
	Hostname       string              `json:"hostname,omitempty"`
	DryRun         bool                `json:"dry_run"`
	GPUs           []GPUSnapshot       `json:"gpus"`
	Tokens         []TokenView         `json:"tokens,omitempty"`
	Reservations   []ReservationView   `json:"reservations,omitempty"`
	Authorizations []AuthorizationView `json:"authorizations,omitempty"`
	SoftClaims     []SoftClaimView     `json:"soft_claims,omitempty"`
	Leases         []Lease             `json:"leases,omitempty"`
	Bypasses       []BypassRule        `json:"bypasses,omitempty"`
	PS             []PSRow             `json:"ps,omitempty"`
}

type TokenView struct {
	ID        string     `json:"id"`
	Key       string     `json:"key,omitempty"`
	KeyStatus string     `json:"key_status,omitempty"`
	Name      string     `json:"name"`
	Mode      string     `json:"mode"`
	Version   int64      `json:"version,omitempty"`
	Managed   bool       `json:"managed,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Revoked   bool       `json:"revoked,omitempty"`
}

type ReservationView struct {
	ID                string    `json:"id"`
	GroupID           string    `json:"group_id,omitempty"`
	ExternalSessionID string    `json:"external_session_id,omitempty"`
	LeaseID           string    `json:"lease_id,omitempty"`
	GPU               int       `json:"gpu"`
	Holder            string    `json:"holder"`
	Purpose           string    `json:"purpose,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	StartsAt          time.Time `json:"starts_at,omitempty"`
	ExpiresAt         time.Time `json:"expires_at"`
	Active            bool      `json:"active"`
	Revoked           bool      `json:"revoked,omitempty"`
}

type AuthorizationView struct {
	ID               string     `json:"id"`
	TokenID          string     `json:"token_id,omitempty"`
	Mode             string     `json:"mode"`
	TokenMode        string     `json:"token_mode"`
	Holder           string     `json:"holder"`
	RunName          string     `json:"run_name,omitempty"`
	UID              int        `json:"uid,omitempty"`
	GID              int        `json:"gid,omitempty"`
	Username         string     `json:"username,omitempty"`
	Command          []string   `json:"command,omitempty"`
	RootPID          int        `json:"root_pid,omitempty"`
	ContainerID      string     `json:"container_id,omitempty"`
	ContainerPattern string     `json:"container_pattern,omitempty"`
	Namespace        string     `json:"namespace,omitempty"`
	LeaseID          string     `json:"lease_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	Active           bool       `json:"active"`
	Revoked          bool       `json:"revoked,omitempty"`
}

type SoftClaimView struct {
	ID                 string    `json:"id"`
	GPU                int       `json:"gpu"`
	AuthorizationID    string    `json:"authorization_id"`
	Holder             string    `json:"holder"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
	RuntimeContainerID string    `json:"-"`
	RuntimeCgroup      string    `json:"-"`
	RuntimePID         int       `json:"-"`
	RuntimeStartTime   uint64    `json:"-"`
}

type KeyStatus struct {
	Now            time.Time           `json:"now"`
	Tokens         []TokenView         `json:"tokens,omitempty"`
	Reservations   []ReservationView   `json:"reservations,omitempty"`
	Authorizations []AuthorizationView `json:"authorizations,omitempty"`
	Bypasses       []BypassRule        `json:"bypasses,omitempty"`
}

type RegisterResult struct {
	Token          string     `json:"token,omitempty"`
	TokenID        string     `json:"token_id,omitempty"`
	GroupID        string     `json:"group_id,omitempty"`
	Mode           string     `json:"mode"`
	ReservationIDs []string   `json:"reservation_ids,omitempty"`
	GPUs           []int      `json:"gpus,omitempty"`
	StartsAt       *time.Time `json:"starts_at,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

type RunResult struct {
	AuthorizationID string `json:"authorization_id"`
	LeaseID         string `json:"lease_id,omitempty"`
	ExitCode        int    `json:"exit_code"`
}

type AllowResult struct {
	AuthorizationID  string     `json:"authorization_id"`
	LeaseID          string     `json:"lease_id,omitempty"`
	Mode             string     `json:"mode"`
	ContainerID      string     `json:"container_id,omitempty"`
	ContainerPattern string     `json:"container_pattern,omitempty"`
	Namespace        string     `json:"namespace,omitempty"`
	Username         string     `json:"username,omitempty"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
}

type PSRow struct {
	ID      string `json:"id"`
	GPU     string `json:"gpu"`
	User    string `json:"user"`
	Command string `json:"command"`
}

const (
	NodeLeaseActive = "active"
	NodeLeaseEnded  = "ended"

	LeaseEndReleased = "released"
	LeaseEndExpired  = "expired"
	LeaseEndRevoked  = "revoked"
)

// NodeLease is a GPU lease as a node daemon holds it. State is NodeLeaseActive
// or NodeLeaseEnded, and EndReason is one of the LeaseEnd values once it ended.
// NextReservationAt is the start of the earliest later reservation on any of
// the lease's GPUs; a renewal never moves ExpiresAt past it.
type NodeLease struct {
	LeaseID           string          `json:"lease_id"`
	GroupID           string          `json:"group_id"`
	Holder            string          `json:"holder"`
	State             string          `json:"state"`
	EndReason         string          `json:"end_reason,omitempty"`
	GPUs              []LeaseGPU      `json:"gpus"`
	Workloads         []LeaseWorkload `json:"workloads"`
	CreatedAt         time.Time       `json:"created_at"`
	ExpiresAt         time.Time       `json:"expires_at"`
	NextReservationAt *time.Time      `json:"next_reservation_at"`
	EndedAt           *time.Time      `json:"ended_at,omitempty"`
}

// LeaseGPU describes one leased GPU. Pointer fields are null when the node
// cannot tell.
type LeaseGPU struct {
	Index      int     `json:"index"`
	UUID       *string `json:"uuid"`
	PCIBusID   *string `json:"pci_bus_id"`
	RenderNode *string `json:"render_node"`
	NUMANode   *int    `json:"numa_node"`
	Vendor     string  `json:"vendor"`
	Model      string  `json:"model"`
}

// LeaseWorkload is a container a lease authorizes. WorkloadID is the
// authorization's auth_ ID. ContainerID and Owner are set only for rootless
// Podman.
type LeaseWorkload struct {
	WorkloadID  string    `json:"workload_id"`
	Runtime     string    `json:"runtime"`
	Container   string    `json:"container"`
	ContainerID *string   `json:"container_id"`
	Owner       *string   `json:"owner"`
	CreatedAt   time.Time `json:"created_at"`
}

// NodeLeaseList is every lease a node holds or ended within the last 24 hours.
type NodeLeaseList struct {
	Leases []NodeLease `json:"leases"`
}
