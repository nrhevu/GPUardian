package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestCommandReportsNotFoundRequiresBoundedDefinitiveStderr(t *testing.T) {
	if !commandReportsNotFound(&commandError{name: "docker", err: errors.New("exit 1"), stderr: "Error: No such object: abc"}) {
		t.Fatal("definitive docker not-found error was not classified")
	}
	if commandReportsNotFound(&commandError{name: "docker", err: errors.New("exit 1"), stderr: "daemon unavailable"}) {
		t.Fatal("infrastructure error was classified as not found")
	}
	if commandReportsNotFound(&commandError{name: "docker", err: errors.New("exit 1"), stderr: "not found", stderrExceeded: true}) {
		t.Fatal("truncated stderr was treated as definitive")
	}
	if commandReportsNotFound(&commandError{name: "docker", err: errors.New("exit 1"), stderr: `context "prod" not found`}) {
		t.Fatal("missing Docker context was classified as a missing container")
	}
	if !commandReportsNotFound(&commandError{name: "podman", err: errors.New("exit 125"), stderr: "Error: no container with name or ID \"trainer\" found: no such container"}) {
		t.Fatal("definitive podman not-found error was not classified")
	}
	if commandReportsNotFound(&commandError{name: "podman", err: errors.New("exit 125"), stderr: "Error: database is locked"}) {
		t.Fatal("podman infrastructure error was classified as not found")
	}
	if !commandReportsNotFound(&commandError{name: "crictl", err: errors.New("exit 1"), stderr: "rpc error: code = NotFound desc = container missing"}) {
		t.Fatal("definitive CRI NotFound status was not classified")
	}
	if commandReportsNotFound(&commandError{name: "crictl", err: errors.New("exit 1"), stderr: "config file not found"}) {
		t.Fatal("missing CRI configuration was classified as a missing container")
	}
}

func TestParsePodmanInspect(t *testing.T) {
	id := strings.Repeat("a", 64)
	tests := []struct {
		name    string
		out     string
		want    PodmanContainer
		wantErr bool
	}{
		{name: "container", out: `[{"Id":"` + strings.ToUpper(id) + `","Name":"trainer","State":{"CgroupPath":"/machine.slice/libpod-` + id + `.scope"}}]`,
			want: PodmanContainer{ID: id, Name: "trainer", CgroupPath: "/machine.slice/libpod-" + id + ".scope"}},
		{name: "stopped container has no cgroup", out: `[{"Id":"` + id + `","Name":"trainer","State":{}}]`,
			want: PodmanContainer{ID: id, Name: "trainer"}},
		{name: "no container", out: `[]`, wantErr: true},
		{name: "two containers", out: `[{"Id":"` + id + `","Name":"a"},{"Id":"` + id + `","Name":"b"}]`, wantErr: true},
		{name: "short id", out: `[{"Id":"abc","Name":"trainer"}]`, wantErr: true},
		{name: "empty name", out: `[{"Id":"` + id + `","Name":""}]`, wantErr: true},
		{name: "not json", out: `Error: something`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parsePodmanInspect([]byte(test.out))
			if (err != nil) != test.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("container = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestCLIResolverInspectsPodmanContainerWithoutFlagInjection(t *testing.T) {
	id := strings.Repeat("a", 64)
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\n" +
		"printf '%s' '[{\"Id\":\"" + id + "\",\"Name\":\"trainer\",\"State\":{\"CgroupPath\":\"/machine.slice/libpod-" + id + ".scope\"}}]'\n"
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	container, err := (CLIResolver{}).InspectPodmanContainer(context.Background(), os.Geteuid(), "trainer")
	if err != nil {
		t.Fatal(err)
	}
	if container.ID != id || container.Name != "trainer" {
		t.Fatalf("container = %+v", container)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(args); got != "container\ninspect\n--\ntrainer\n" {
		t.Fatalf("podman args = %q", got)
	}
}

func TestRunAsUserUsesRootlessIdentity(t *testing.T) {
	identity, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("no nobody user on this host")
	}
	uid, _ := strconv.Atoi(identity.Uid)
	gid, _ := strconv.Atoi(identity.Gid)
	root := t.TempDir()
	original := userRuntimeRoot
	userRuntimeRoot = root
	t.Cleanup(func() { userRuntimeRoot = original })

	if err := runAsUser(exec.Command("podman"), uid); err == nil || !strings.Contains(err.Error(), "no systemd user session") {
		t.Fatalf("owner without a runtime directory: err = %v", err)
	}
	runtimeDir := filepath.Join(root, identity.Uid)
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("podman")
	cmd.Env = []string{"KEY=leaked"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := runAsUser(cmd, uid); err != nil {
		t.Fatal(err)
	}
	credential := cmd.SysProcAttr.Credential
	if !cmd.SysProcAttr.Setpgid || int(credential.Uid) != uid || int(credential.Gid) != gid ||
		len(credential.Groups) != 1 || int(credential.Groups[0]) != gid {
		t.Fatalf("process attributes = %+v, credential = %+v; want uid %d gid %d in its own group", cmd.SysProcAttr, credential, uid, gid)
	}
	want := []string{
		"HOME=" + identity.HomeDir,
		"USER=nobody",
		"LOGNAME=nobody",
		"XDG_RUNTIME_DIR=" + runtimeDir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtimeDir + "/bus",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	if strings.Join(cmd.Env, "\n") != strings.Join(want, "\n") || cmd.Dir != "/" {
		t.Fatalf("env = %q dir = %q", cmd.Env, cmd.Dir)
	}
}

func TestCLIResolverPodmanTimeoutKillsDescendants(t *testing.T) {
	dir := t.TempDir()
	// The backgrounded sleep inherits stdout, like a Podman child that
	// re-executed into the user namespace and was then stopped.
	script := "#!/bin/sh\nsleep 30 &\nsleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	started := time.Now()
	_, err := (CLIResolver{Timeout: 200 * time.Millisecond}).InspectPodmanContainer(context.Background(), os.Geteuid(), "trainer")
	if err == nil {
		t.Fatal("hung podman inspect succeeded")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("hung podman inspect returned after %v, want the timeout plus the wait delay", elapsed)
	}
}

func TestCombineNamespaceErrorsRequiresAllAvailableResolversToAgree(t *testing.T) {
	transient := errors.New("CRI socket unavailable")
	if err := combineNamespaceErrors(transient, ErrNotFound); errors.Is(err, ErrNotFound) {
		t.Fatalf("transient CRI failure plus kubectl absence became definitive: %v", err)
	}
	if err := combineNamespaceErrors(ErrNotFound, ErrNotFound); !errors.Is(err, ErrNotFound) {
		t.Fatalf("two definitive misses were not classified as absent: %v", err)
	}
	if err := combineNamespaceErrors(exec.ErrNotFound, ErrNotFound); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unavailable CRI plus definitive kubectl miss was not classified as absent: %v", err)
	}
}

func TestFindNamespaceUsesTrustedCRIStatusMetadata(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "status label",
			raw:  `{"status":{"labels":{"io.kubernetes.pod.namespace":"training"}}}`,
			want: "training",
		},
		{
			name: "status annotation",
			raw:  `{"status":{"annotations":{"io.kubernetes.pod.namespace":"inference"}}}`,
			want: "inference",
		},
		{
			name: "empty label falls back to annotation",
			raw:  `{"status":{"labels":{"io.kubernetes.pod.namespace":""},"annotations":{"io.kubernetes.pod.namespace":"batch"}}}`,
			want: "batch",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var value any
			if err := json.Unmarshal([]byte(test.raw), &value); err != nil {
				t.Fatal(err)
			}
			if got := findNamespace(value); got != test.want {
				t.Fatalf("findNamespace() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestFindNamespaceRejectsUntrustedNestedFields(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "top-level namespace", raw: `{"namespace":"attacker"}`},
		{name: "top-level labels", raw: `{"labels":{"io.kubernetes.pod.namespace":"attacker"}}`},
		{name: "top-level annotations", raw: `{"annotations":{"io.kubernetes.pod.namespace":"attacker"}}`},
		{name: "status metadata namespace", raw: `{"status":{"metadata":{"namespace":"attacker"}}}`},
		{name: "nested status annotations", raw: `{"status":{"info":{"annotations":{"io.kubernetes.pod.namespace":"attacker"}}}}`},
		{name: "arbitrary recursive namespace", raw: `{"info":{"runtimeSpec":{"namespace":"attacker"}}}`},
		{name: "array nested labels", raw: `{"status":{"children":[{"labels":{"io.kubernetes.pod.namespace":"attacker"}}]}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var value any
			if err := json.Unmarshal([]byte(test.raw), &value); err != nil {
				t.Fatal(err)
			}
			if got := findNamespace(value); got != "" {
				t.Fatalf("findNamespace() trusted adversarial namespace %q", got)
			}
		})
	}
}

func TestFindKubernetesWorkloadUsesTrustedCRIStatusMetadata(t *testing.T) {
	var value any
	if err := json.Unmarshal([]byte(`{
		"status": {
			"metadata": {"name": "worker"},
			"labels": {
				"io.kubernetes.pod.namespace": "training",
				"io.kubernetes.pod.name": "trainer-0",
				"io.kubernetes.container.name": "trainer"
			}
		}
	}`), &value); err != nil {
		t.Fatal(err)
	}
	got := findKubernetesWorkload(value)
	want := (KubernetesWorkload{Namespace: "training", PodName: "trainer-0", ContainerName: "trainer"})
	if got != want {
		t.Fatalf("workload = %+v, want %+v", got, want)
	}
}

func TestMatchingContainerNameIncludesInitContainers(t *testing.T) {
	full := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	statuses := []KubeContainerStatus{{Name: "setup", ContainerID: "containerd://" + full}}
	name, ok := matchingContainerName(statuses, full, shortID(full))
	if !ok || name != "setup" {
		t.Fatalf("matching container = %q, %v", name, ok)
	}
}

type countingResolver struct {
	dockerNameCalls int
	onDockerName    func()
}

func (r *countingResolver) ResolveDockerContainer(context.Context, string) (string, error) {
	return "id", nil
}

func (r *countingResolver) DockerContainerName(context.Context, string) (string, error) {
	r.dockerNameCalls++
	if r.onDockerName != nil {
		r.onDockerName()
	}
	return "trainer", nil
}

type blockingResolver struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
}

type countingWorkloadResolver struct {
	calls int
}

func (r *countingWorkloadResolver) ResolveDockerContainer(context.Context, string) (string, error) {
	return "id", nil
}

func (r *countingWorkloadResolver) DockerContainerName(context.Context, string) (string, error) {
	return "trainer", nil
}

func (r *countingWorkloadResolver) NamespaceForContainer(context.Context, string) (string, error) {
	return "training", nil
}

func (r *countingWorkloadResolver) KubernetesWorkloadForContainer(context.Context, string) (KubernetesWorkload, error) {
	r.calls++
	return KubernetesWorkload{Namespace: "training", PodName: "trainer-0", ContainerName: "worker"}, nil
}

func (r *blockingResolver) ResolveDockerContainer(context.Context, string) (string, error) {
	return "id", nil
}

func (r *blockingResolver) DockerContainerName(context.Context, string) (string, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	select {
	case r.started <- struct{}{}:
	default:
	}
	<-r.release
	return "trainer", nil
}

func (r *blockingResolver) NamespaceForContainer(context.Context, string) (string, error) {
	return "training", nil
}

func (r *countingResolver) NamespaceForContainer(context.Context, string) (string, error) {
	return "training", nil
}

func TestCachedResolverExpiresFromLookupCompletion(t *testing.T) {
	now := time.Unix(100, 0)
	base := &countingResolver{onDockerName: func() { now = now.Add(10 * time.Second) }}
	resolver := NewCachedResolver(base)
	resolver.TTL = time.Second
	resolver.now = func() time.Time { return now }
	if _, err := resolver.DockerContainerName(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.DockerContainerName(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	if base.dockerNameCalls != 1 {
		t.Fatalf("slow lookup was expired at insertion: calls=%d", base.dockerNameCalls)
	}
}

func TestCachedResolverCoalescesConcurrentLookup(t *testing.T) {
	base := &blockingResolver{started: make(chan struct{}, 1), release: make(chan struct{})}
	resolver := NewCachedResolver(base)
	const workers = 16
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := resolver.DockerContainerName(context.Background(), "abc")
			errCh <- err
		}()
	}
	close(start)
	<-base.started
	close(base.release)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	base.mu.Lock()
	calls := base.calls
	base.mu.Unlock()
	if calls != 1 {
		t.Fatalf("concurrent runtime lookups = %d, want 1", calls)
	}
}

func TestCachedResolverReusesAndExpiresLookup(t *testing.T) {
	base := &countingResolver{}
	now := time.Unix(100, 0)
	resolver := NewCachedResolver(base)
	resolver.TTL = time.Second
	resolver.now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		if _, err := resolver.DockerContainerName(context.Background(), "ABC"); err != nil {
			t.Fatal(err)
		}
	}
	if base.dockerNameCalls != 1 {
		t.Fatalf("runtime lookups = %d, want 1", base.dockerNameCalls)
	}
	now = now.Add(time.Second)
	if _, err := resolver.DockerContainerName(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	if base.dockerNameCalls != 2 {
		t.Fatalf("runtime lookups after expiry = %d, want 2", base.dockerNameCalls)
	}
}

func TestCachedResolverReusesFullKubernetesWorkload(t *testing.T) {
	base := &countingWorkloadResolver{}
	resolver := NewCachedResolver(base)
	for i := 0; i < 2; i++ {
		workload, err := resolver.KubernetesWorkloadForContainer(context.Background(), "ABC")
		if err != nil {
			t.Fatal(err)
		}
		if workload.PodName != "trainer-0" || workload.ContainerName != "worker" {
			t.Fatalf("workload = %+v", workload)
		}
	}
	if base.calls != 1 {
		t.Fatalf("runtime workload lookups = %d, want 1", base.calls)
	}
}

func TestParseDockerContainersReadsIDsAndAliases(t *testing.T) {
	out := []byte("ABC123\ttrainer\n\ndef456\tprimary,/alias\nfff789\t\n")
	containers, err := parseDockerContainers(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []DockerContainer{
		{ID: "abc123", Names: []string{"trainer"}},
		{ID: "def456", Names: []string{"primary", "alias"}},
		{ID: "fff789"},
	}
	if len(containers) != len(want) {
		t.Fatalf("containers = %+v, want %+v", containers, want)
	}
	for i := range want {
		if containers[i].ID != want[i].ID || strings.Join(containers[i].Names, ",") != strings.Join(want[i].Names, ",") {
			t.Fatalf("containers[%d] = %+v, want %+v", i, containers[i], want[i])
		}
	}
	if _, err := parseDockerContainers([]byte("\ttrainer\n")); err == nil {
		t.Fatal("a row without a container id was accepted")
	}
}
