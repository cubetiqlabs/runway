package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubetiqlabs/runway/internal/domain"
	"github.com/google/uuid"
)

func TestDockerProvisionerPing(t *testing.T) {
	healthy := true
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			if healthy {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("OK"))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("daemon error"))
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisioner(ts.URL)
	if err := prov.Ping(context.Background()); err != nil {
		t.Fatalf("expected Ping to succeed, got: %v", err)
	}

	healthy = false
	if err := prov.Ping(context.Background()); err == nil {
		t.Fatal("expected Ping to fail when daemon returns 500")
	}
}

func TestDockerProvisionerRequiresJITConfig(t *testing.T) {
	prov := NewDockerProvisioner("http://127.0.0.1:0")
	_, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:   uuid.New(),
		RunnerName: "runway-test-1",
		Pool: domain.RunnerPool{
			Slug:     "test",
			VCPU:     2,
			MemoryMB: 1024,
		},
	})
	if err == nil || !strings.Contains(err.Error(), "encoded_jit_config") {
		t.Fatalf("expected missing encoded_jit_config error, got: %v", err)
	}
}

func TestDockerProvisionerPullOn404AndClampResources(t *testing.T) {
	var pulledImage string
	var pulledTag string
	var createCalls int
	var startedID string
	var capturedCreate struct {
		Image      string   `json:"Image"`
		Entrypoint []string `json:"Entrypoint"`
		Cmd        []string `json:"Cmd"`
		Env        []string `json:"Env"`
		HostConfig struct {
			AutoRemove bool  `json:"AutoRemove"`
			Init       bool  `json:"Init"`
			PidsLimit  int64 `json:"PidsLimit"`
			NanoCpus   int64 `json:"NanoCpus"`
			Memory     int64 `json:"Memory"`
			ShmSize    int64 `json:"ShmSize"`
		} `json:"HostConfig"`
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			w.Header().Set("Content-Type", "application/json")
			// 2 vCPU host with 4 GiB RAM
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     2,
				"MemTotal": int64(4) * 1024 * 1024 * 1024,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/images/create":
			pulledImage = r.URL.Query().Get("fromImage")
			pulledTag = r.URL.Query().Get("tag")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"Pulling from actions/actions-runner"}` + "\n" + `{"status":"Downloaded newer image"}` + "\n"))
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			createCalls++
			if err := json.NewDecoder(r.Body).Decode(&capturedCreate); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			if createCalls == 1 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such image"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"container-abc123"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/containers/container-abc123/start":
			startedID = "container-abc123"
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected Docker API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisioner(ts.URL)
	res, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runway-ubuntu-4vcpu-99-abcdef",
		EncodedJITConfig: "super-secret-jit-payload",
		Pool: domain.RunnerPool{
			Slug:           "runway-ubuntu-4vcpu",
			ContainerImage: "ghcr.io/actions/actions-runner:latest",
			VCPU:           4,    // exceeds host NCPU (2)
			MemoryMB:       8192, // exceeds 85% of 4 GiB
		},
	})
	if err != nil {
		t.Fatalf("expected Provision to succeed, got: %v", err)
	}
	if res.ProviderRef != "container-abc123" || startedID != "container-abc123" {
		t.Fatalf("unexpected container ref/start: %+v started=%q", res, startedID)
	}
	if createCalls != 2 {
		t.Fatalf("expected 2 create calls (404 -> pull -> 201), got %d", createCalls)
	}
	if pulledImage != "ghcr.io/actions/actions-runner" || pulledTag != "latest" {
		t.Fatalf("unexpected pull params: image=%q tag=%q", pulledImage, pulledTag)
	}
	if len(capturedCreate.Entrypoint) != 2 || capturedCreate.Entrypoint[0] != "/bin/sh" {
		t.Fatalf("expected /bin/sh -c entrypoint, got %v", capturedCreate.Entrypoint)
	}
	if len(capturedCreate.Cmd) != 1 || !strings.Contains(capturedCreate.Cmd[0], "--jitconfig") || !strings.Contains(capturedCreate.Cmd[0], "unset ENCODED_JIT_CONFIG") || !strings.Contains(capturedCreate.Cmd[0], "/home/runner/.env") || !strings.Contains(capturedCreate.Cmd[0], "RUNNER_TOOL_CACHE") || !strings.Contains(capturedCreate.Cmd[0], "is_rw_exec_dir") || !strings.Contains(capturedCreate.Cmd[0], "/home/runner/.cargo/bin") || !strings.Contains(capturedCreate.Cmd[0], "${CARGO_HOME}/bin") || !strings.Contains(capturedCreate.Cmd[0], "RUSTUP_HOME=/home/runner/.rustup") {
		t.Fatalf("unexpected runner cmd: %v", capturedCreate.Cmd)
	}
	if out, err := exec.Command("sh", "-n", "-c", capturedCreate.Cmd[0]).CombinedOutput(); err != nil {
		t.Fatalf("defaultRunnerCmd failed POSIX sh -n syntax check: %v (%s)", err, string(out))
	}
	if capturedCreate.HostConfig.NanoCpus != 2_000_000_000 {
		t.Fatalf("expected NanoCpus clamped to 2 vCPU, got %d", capturedCreate.HostConfig.NanoCpus)
	}
	hostMemTotal := int64(4) * 1024 * 1024 * 1024
	wantMaxMem := int64(float64(hostMemTotal) * 0.85)
	if capturedCreate.HostConfig.Memory != wantMaxMem {
		t.Fatalf("expected Memory clamped to %d, got %d", wantMaxMem, capturedCreate.HostConfig.Memory)
	}
	if !capturedCreate.HostConfig.Init || capturedCreate.HostConfig.PidsLimit != 4096 || capturedCreate.HostConfig.ShmSize < 64*1024*1024 {
		t.Fatalf("expected Init=true, PidsLimit=4096, and ShmSize>=64MiB, got %+v", capturedCreate.HostConfig)
	}
	if !containsString(capturedCreate.Env, "CI=true") {
		t.Fatalf("expected CI=true in Env, got %v", capturedCreate.Env)
	}
	if containsString(capturedCreate.Env, "RUNNER_TOOL_CACHE=/opt/hostedtoolcache") {
		t.Fatalf("expected RUNNER_TOOL_CACHE not forced in Env, got %v", capturedCreate.Env)
	}
}

func TestDockerProvisionerMaybeRefreshLatest(t *testing.T) {
	pulled := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/images/create" {
			pulled <- r.URL.Query().Get("fromImage") + ":" + r.URL.Query().Get("tag")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"Pull complete"}`+"\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	p := NewDockerProvisioner(srv.URL)
	p.pullMu.Lock()
	p.lastPulled["ghcr.io/cubetiqlabs/runway-runner:latest"] = time.Now().Add(-latestRefreshInterval - time.Minute)
	p.pullMu.Unlock()

	p.recordAndMaybeRefreshLatest("ghcr.io/cubetiqlabs/runway-runner:latest", false, false)

	select {
	case got := <-pulled:
		if got != "ghcr.io/cubetiqlabs/runway-runner:latest" {
			t.Fatalf("unexpected refreshed image: %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background :latest refresh pull")
	}

	// ImageCacheEnabled=true must skip background :latest refresh pulls for third-party images.
	p.pullMu.Lock()
	p.lastPulled["docker:latest"] = time.Now().Add(-latestRefreshInterval - time.Minute)
	p.pullMu.Unlock()
	p.recordAndMaybeRefreshLatest("docker:latest", false, true)
	select {
	case got := <-pulled:
		t.Fatalf("unexpected pull for third-party image when imageCacheEnabled=true: %s", got)
	case <-time.After(100 * time.Millisecond):
	}

	// ImageCacheEnabled=true must still refresh defaultRunnerImage :latest so tool updates propagate.
	p.pullMu.Lock()
	p.lastPulled[defaultRunnerImage] = time.Now().Add(-latestRefreshInterval - time.Minute)
	p.pullMu.Unlock()
	p.recordAndMaybeRefreshLatest(defaultRunnerImage, false, true)
	select {
	case got := <-pulled:
		if got != defaultRunnerImage {
			t.Fatalf("unexpected refreshed default image: %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for defaultRunnerImage refresh pull with imageCacheEnabled=true")
	}

	// Non-latest tag should not trigger a background pull.
	p.pullMu.Lock()
	p.lastPulled["ghcr.io/cubetiqlabs/runway-runner:v1.0.0"] = time.Now().Add(-latestRefreshInterval - time.Minute)
	p.pullMu.Unlock()
	p.recordAndMaybeRefreshLatest("ghcr.io/cubetiqlabs/runway-runner:v1.0.0", false, false)

	select {
	case got := <-pulled:
		t.Fatalf("unexpected pull for non-latest tag: %s", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestDockerProvisionerPrewarmImages(t *testing.T) {
	var pulled []string
	var inspected []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			inspected = append(inspected, r.URL.Path)
			if strings.Contains(r.URL.Path, "v1.0.0") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"Id":"sha256:pinned"}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/images/create":
			pulled = append(pulled, r.URL.Query().Get("fromImage")+":"+r.URL.Query().Get("tag"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"Pull complete"}`+"\n")
		default:
			t.Fatalf("unexpected docker request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	p := NewDockerProvisioner(srv.URL)
	p.PrewarmImages(context.Background(), []string{
		defaultRunnerImage,
		"ghcr.io/cubetiqlabs/runway-runner:v1.0.0",
		"ghcr.io/cubetiqlabs/runway-runner:v2.0.0",
	})

	if len(pulled) != 2 || pulled[0] != defaultRunnerImage || pulled[1] != "ghcr.io/cubetiqlabs/runway-runner:v2.0.0" {
		t.Fatalf("expected pulls for %s and v2.0.0 only, got pulled=%v inspected=%v", defaultRunnerImage, pulled, inspected)
	}
	p.pullMu.Lock()
	_, recorded := p.lastPulled[defaultRunnerImage]
	p.pullMu.Unlock()
	if !recorded {
		t.Fatalf("expected PrewarmImages to record lastPulled for %s", defaultRunnerImage)
	}
}

func TestDockerProvisionerDinDAndHostSocketModes(t *testing.T) {
	var captured struct {
		Env        []string `json:"Env"`
		HostConfig struct {
			NetworkMode string   `json:"NetworkMode"`
			Binds       []string `json:"Binds"`
			GroupAdd    []string `json:"GroupAdd"`
		} `json:"HostConfig"`
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": 4, "MemTotal": int64(8) * 1024 * 1024 * 1024})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/containers/cid-1/start":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer ts.Close()

	// 1. DinD sidecar mode
	provDinD := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		RunnerDockerHost: "tcp://runner-dind:2375",
		RunnerNetwork:    "runway-runner-net",
	})
	_, err := provDinD.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-dind-1",
		EncodedJITConfig: "jit-1",
		Pool:             domain.RunnerPool{Slug: "test", VCPU: 2, MemoryMB: 1024},
	})
	if err != nil {
		t.Fatalf("DinD provision failed: %v", err)
	}
	if !containsString(captured.Env, "DOCKER_HOST=tcp://runner-dind:2375") {
		t.Fatalf("expected DOCKER_HOST=tcp://runner-dind:2375 in Env, got %v", captured.Env)
	}
	if captured.HostConfig.NetworkMode != "runway-runner-net" || len(captured.HostConfig.Binds) != 0 {
		t.Fatalf("unexpected DinD HostConfig: %+v", captured.HostConfig)
	}

	// 2. Host socket mount opt-in mode
	captured = struct {
		Env        []string `json:"Env"`
		HostConfig struct {
			NetworkMode string   `json:"NetworkMode"`
			Binds       []string `json:"Binds"`
			GroupAdd    []string `json:"GroupAdd"`
		} `json:"HostConfig"`
	}{}
	provSock := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		MountDockerSocket: true,
		RunnerDockerGID:   "999",
	})
	_, err = provSock.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-sock-1",
		EncodedJITConfig: "jit-2",
		Pool:             domain.RunnerPool{Slug: "test", VCPU: 2, MemoryMB: 1024},
	})
	if err != nil {
		t.Fatalf("socket mount provision failed: %v", err)
	}
	if !containsString(captured.Env, "DOCKER_HOST=unix:///var/run/docker.sock") {
		t.Fatalf("expected unix socket DOCKER_HOST in Env, got %v", captured.Env)
	}
	if len(captured.HostConfig.Binds) != 1 || captured.HostConfig.Binds[0] != "/var/run/docker.sock:/var/run/docker.sock" {
		t.Fatalf("expected docker.sock bind, got %+v", captured.HostConfig.Binds)
	}
	if len(captured.HostConfig.GroupAdd) != 1 || captured.HostConfig.GroupAdd[0] != "999" {
		t.Fatalf("expected GroupAdd [999], got %+v", captured.HostConfig.GroupAdd)
	}
	if captured.HostConfig.NetworkMode != "host" {
		t.Fatalf("expected NetworkMode=host in host docker mode, got %q", captured.HostConfig.NetworkMode)
	}
}

func containsString(items []string, want string) bool {
	for _, s := range items {
		if s == want {
			return true
		}
	}
	return false
}

func TestDockerProvisionerTerminateStatuses(t *testing.T) {
	statusCode := http.StatusNoContent
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		if statusCode >= 400 {
			_, _ = w.Write([]byte(`{"message":"status"}`))
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisioner(ts.URL)
	for _, code := range []int{http.StatusOK, http.StatusNoContent, http.StatusNotFound, http.StatusConflict} {
		statusCode = code
		if err := prov.Terminate(context.Background(), "cid-test"); err != nil {
			t.Fatalf("expected Terminate to treat HTTP %d as nil, got %v", code, err)
		}
	}

	statusCode = http.StatusInternalServerError
	if err := prov.Terminate(context.Background(), "cid-test"); err == nil {
		t.Fatal("expected Terminate to fail on HTTP 500")
	}
}

func TestDockerProvisionerIsolatedDinDRuncPod(t *testing.T) {
	var createdVolume string
	var deletes []string
	creates := make(map[string]map[string]any)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     4,
				"MemTotal": int64(8) * 1024 * 1024 * 1024,
				"Runtimes": map[string]any{"runc": map[string]any{}},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/volumes/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/create":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			createdVolume, _ = req["Name"].(string)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": createdVolume})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			name := r.URL.Query().Get("name")
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			creates[name] = req
			id := "id-" + name
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wait"):
			_ = json.NewEncoder(w).Encode(map[string]any{"StatusCode": 0})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"State": map[string]any{"Running": true},
				"NetworkSettings": map[string]any{
					"IPAddress": "172.17.0.8",
					"Networks": map[string]any{
						"bridge": map[string]any{"IPAddress": "172.17.0.8"},
					},
				},
			})
		case r.Method == http.MethodDelete:
			deletes = append(deletes, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected Docker API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	runnerID := uuid.New()
	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   true,
		SandboxRuntime: "auto",
	})
	res, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         runnerID,
		RunnerName:       "runner-iso-runc",
		EncodedJITConfig: "jit-secret",
		Pool:             domain.RunnerPool{Slug: "pool", VCPU: 2, MemoryMB: 2048},
	})
	if err != nil {
		t.Fatalf("Provision failed: %v", err)
	}
	if !strings.HasPrefix(res.ProviderRef, "pod:") {
		t.Fatalf("expected pod:... ProviderRef, got %q", res.ProviderRef)
	}
	if createdVolume == "" {
		t.Fatal("expected per-job volume creation")
	}

	runnerReq := creates["runner-iso-runc"]
	if runnerReq == nil {
		t.Fatal("expected runner container create payload")
	}
	hc := runnerReq["HostConfig"].(map[string]any)
	if !strings.HasPrefix(hc["NetworkMode"].(string), "container:id-runway-dind-") {
		t.Fatalf("expected runner NetworkMode attached to DinD sidecar, got %v", hc["NetworkMode"])
	}
	if int64(hc["MemorySwap"].(float64)) != int64(2048)*1024*1024 {
		t.Fatalf("expected MemorySwap locked equal to Memory, got %v", hc["MemorySwap"])
	}
	var envList []string
	for _, e := range runnerReq["Env"].([]any) {
		envList = append(envList, e.(string))
	}
	if !containsString(envList, "DOCKER_HOST=tcp://172.17.0.8:2375") {
		t.Fatalf("expected DOCKER_HOST=tcp://172.17.0.8:2375 (routable from sibling containers), got %v", envList)
	}

	var sidecarReq map[string]any
	for name, reqBody := range creates {
		if strings.HasPrefix(name, "runway-dind-") {
			sidecarReq = reqBody
			break
		}
	}
	if sidecarReq == nil {
		t.Fatal("expected DinD sidecar create payload")
	}
	epRaw, ok := sidecarReq["Entrypoint"].([]any)
	if !ok || len(epRaw) < 4 || epRaw[0] != "/bin/sh" || epRaw[1] != "-c" || epRaw[3] != "--" {
		t.Fatalf("expected DinD sidecar Entrypoint initializing _work before dockerd, got %v", sidecarReq["Entrypoint"])
	}
	initScript, _ := epRaw[2].(string)
	for _, want := range []string{
		"/home/runner/_work/_temp",
		"/home/runner/_work/_tool",
		"/home/runner/_work/_actions",
		"chown 1001:1001",
		"chmod 0777",
		`exec dockerd-entrypoint.sh "$@"`,
	} {
		if !strings.Contains(initScript, want) {
			t.Fatalf("expected sidecar init script to contain %q, got %q", want, initScript)
		}
	}
	if strings.Contains(initScript, "chown -R") {
		t.Fatalf("sidecar init script must not run recursive chown -R on /home/runner/_work: %q", initScript)
	}
	cmdRaw, _ := sidecarReq["Cmd"].([]any)
	if len(cmdRaw) < 3 || cmdRaw[0] != "--host=unix:///var/run/docker.sock" || cmdRaw[1] != "--host=tcp://0.0.0.0:2375" || cmdRaw[2] != "--tls=false" {
		t.Fatalf("expected sidecar Cmd exposing unix socket and 0.0.0.0:2375, got %v", cmdRaw)
	}

	healthy, err := prov.Healthy(context.Background(), res.ProviderRef)
	if err != nil || !healthy {
		t.Fatalf("expected Healthy=true, got healthy=%v err=%v", healthy, err)
	}
	if err := prov.Terminate(context.Background(), res.ProviderRef); err != nil {
		t.Fatalf("Terminate failed: %v", err)
	}
	joined := strings.Join(deletes, ",")
	if !strings.Contains(joined, "/containers/id-runner-iso-runc") || !strings.Contains(joined, "/containers/id-runway-dind-") || !strings.Contains(joined, "/volumes/"+createdVolume) {
		t.Fatalf("expected runner, sidecar, and volume deleted, got %v", deletes)
	}
}

func TestDockerProvisionerIsolatedDinDGVisorSandbox(t *testing.T) {
	var deletes []string
	creates := make(map[string]map[string]any)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     4,
				"MemTotal": int64(8) * 1024 * 1024 * 1024,
				"Runtimes": map[string]any{"runc": map[string]any{}, "runsc": map[string]any{}},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/volumes/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/create":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": req["Name"]})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			name := r.URL.Query().Get("name")
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			creates[name] = req
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "id-" + name})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/containers/id-runway-dind-") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"State": map[string]any{"Running": true},
				"NetworkSettings": map[string]any{
					"IPAddress": "172.17.0.9",
					"Networks": map[string]any{
						"bridge": map[string]any{"IPAddress": "172.17.0.9"},
					},
				},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wait"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NetworkSettings": map[string]any{
					"IPAddress": "172.17.0.10",
					"Networks": map[string]any{
						"bridge": map[string]any{"IPAddress": "172.17.0.10"},
					},
				},
			})
		case r.Method == http.MethodDelete:
			deletes = append(deletes, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected Docker API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   true,
		SandboxRuntime: "auto",
	})
	res, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-gvisor-1",
		EncodedJITConfig: "jit-secret",
		Pool:             domain.RunnerPool{Slug: "pool", VCPU: 2, MemoryMB: 2048},
	})
	if err != nil {
		t.Fatalf("Provision failed: %v", err)
	}

	runnerReq := creates["runner-gvisor-1"]
	hc := runnerReq["HostConfig"].(map[string]any)
	if hc["Runtime"] != "runsc" || hc["NetworkMode"] != "bridge" {
		t.Fatalf("expected Runtime=runsc and NetworkMode=bridge, got Runtime=%v NetworkMode=%v", hc["Runtime"], hc["NetworkMode"])
	}
	var dnsList []string
	for _, d := range hc["Dns"].([]any) {
		dnsList = append(dnsList, d.(string))
	}
	if len(dnsList) != 2 || dnsList[0] != "1.1.1.1" || dnsList[1] != "8.8.8.8" {
		t.Fatalf("expected default gVisor Dns [1.1.1.1 8.8.8.8], got %v", dnsList)
	}
	var hosts []string
	for _, h := range hc["ExtraHosts"].([]any) {
		hosts = append(hosts, h.(string))
	}
	if !containsString(hosts, "dind:172.17.0.9") {
		t.Fatalf("expected ExtraHosts [dind:172.17.0.9], got %v", hosts)
	}
	var envList []string
	for _, e := range runnerReq["Env"].([]any) {
		envList = append(envList, e.(string))
	}
	if !containsString(envList, "DOCKER_HOST=tcp://172.17.0.9:2375") || !containsString(envList, "RUNWAY_DIND_PORT_PROXY=1") {
		t.Fatalf("expected DOCKER_HOST=tcp://172.17.0.9:2375 and RUNWAY_DIND_PORT_PROXY=1, got %v", envList)
	}
	var gvisorSidecar map[string]any
	for name, body := range creates {
		if strings.HasPrefix(name, "runway-dind-") {
			gvisorSidecar = body
			break
		}
	}
	if gvisorSidecar != nil {
		cmdRaw, _ := gvisorSidecar["Cmd"].([]any)
		if len(cmdRaw) < 3 || cmdRaw[0] != "--host=unix:///var/run/docker.sock" || cmdRaw[1] != "--host=tcp://0.0.0.0:2375" || cmdRaw[2] != "--tls=false" {
			t.Fatalf("expected gVisor sidecar Cmd exposing unix socket and 0.0.0.0:2375, got %v", cmdRaw)
		}
	}

	if err := prov.Terminate(context.Background(), res.ProviderRef); err != nil {
		t.Fatalf("Terminate failed: %v", err)
	}
	joined := strings.Join(deletes, ",")
	if !strings.Contains(joined, "/containers/id-runner-gvisor-1") || !strings.Contains(joined, "/containers/id-runway-dind-") {
		t.Fatalf("expected runner and sidecar deleted on Terminate, got %v", deletes)
	}

	// Verify explicit RunnerDNS override is honored.
	provCustomDNS := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   true,
		SandboxRuntime: "gvisor",
		RunnerDNS:      []string{"10.0.0.53"},
	})
	if _, err := provCustomDNS.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-gvisor-custom-dns",
		EncodedJITConfig: "jit-secret",
		Pool:             domain.RunnerPool{Slug: "pool", VCPU: 2, MemoryMB: 2048},
	}); err != nil {
		t.Fatalf("Provision with custom DNS failed: %v", err)
	}
	customHC := creates["runner-gvisor-custom-dns"]["HostConfig"].(map[string]any)
	customDNS := customHC["Dns"].([]any)
	if len(customDNS) != 1 || customDNS[0].(string) != "10.0.0.53" {
		t.Fatalf("expected custom RunnerDNS [10.0.0.53], got %v", customDNS)
	}
}

func TestDockerProvisionerStrictGVisorFailsWhenUnavailable(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/info" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     4,
				"MemTotal": int64(8) * 1024 * 1024 * 1024,
				"Runtimes": map[string]any{"runc": map[string]any{}},
			})
			return
		}
		t.Fatalf("expected no resource creation when strict runsc unavailable, got %s %s", r.Method, r.URL.Path)
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   true,
		SandboxRuntime: "gvisor",
	})
	_, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-strict-fail",
		EncodedJITConfig: "jit-secret",
		Pool:             domain.RunnerPool{Slug: "pool", VCPU: 2, MemoryMB: 1024},
	})
	if err == nil || !strings.Contains(err.Error(), "runsc") {
		t.Fatalf("expected error mentioning runsc when strict gvisor unavailable, got %v", err)
	}
}

func TestDockerProvisionerUltraBuildCacheAndForkRO(t *testing.T) {
	var createdVolumes []string
	var deletedPaths []string
	creates := make(map[string]map[string]any)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     8,
				"MemTotal": int64(16) * 1024 * 1024 * 1024,
				"Runtimes": map[string]any{"runc": map[string]any{}},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/volumes/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/create":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			name, _ := req["Name"].(string)
			createdVolumes = append(createdVolumes, name)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": name})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			name := r.URL.Query().Get("name")
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			creates[name] = req
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "id-" + name})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wait"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NetworkSettings": map[string]any{
					"IPAddress": "172.17.0.10",
					"Networks": map[string]any{
						"bridge": map[string]any{"IPAddress": "172.17.0.10"},
					},
				},
			})
		case r.Method == http.MethodDelete:
			deletedPaths = append(deletedPaths, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected Docker API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   true,
		SandboxRuntime: "auto",
		CacheEnabled:   true,
	})

	// 1. Trusted ultra build mounts RW repo cache + DinD slot cache + tmpfs + ulimits.
	res, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-ultra-1",
		EncodedJITConfig: "jit-1",
		RepoFullName:     "cubetiqlabs/runway",
		IsForkPR:         false,
		Pool: domain.RunnerPool{
			Slug:         "ultra-8",
			VCPU:         8,
			MemoryMB:     8192,
			BuildProfile: "ultra",
			CacheEnabled: true,
			CacheScope:   "repo",
		},
	})
	if err != nil {
		t.Fatalf("Ultra Provision failed: %v", err)
	}
	if !strings.Contains(res.ProviderRef, "d=runway-dind-cache-") {
		t.Fatalf("expected DinD slot cache in ProviderRef, got %q", res.ProviderRef)
	}
	hc := creates["runner-ultra-1"]["HostConfig"].(map[string]any)
	if int64(hc["PidsLimit"].(float64)) != 8192 {
		t.Fatalf("expected PidsLimit=8192 for ultra build, got %v", hc["PidsLimit"])
	}
	if _, ok := hc["Tmpfs"].(map[string]any); !ok {
		t.Fatalf("expected Tmpfs mounts for ultra build, got %v", hc["Tmpfs"])
	}
	var binds []string
	for _, b := range hc["Binds"].([]any) {
		binds = append(binds, b.(string))
	}
	hasRWCache := false
	for _, b := range binds {
		if strings.HasSuffix(b, ":/runway-cache") {
			hasRWCache = true
		}
	}
	if !hasRWCache {
		t.Fatalf("expected RW /runway-cache bind, got %v", binds)
	}

	// Terminate must keep persistent cache volumes intact while deleting ephemeral work volume.
	if err := prov.Terminate(context.Background(), res.ProviderRef); err != nil {
		t.Fatalf("Terminate failed: %v", err)
	}
	for _, dp := range deletedPaths {
		if strings.Contains(dp, "runway-cache-") || strings.Contains(dp, "runway-dind-cache-") {
			t.Fatalf("persistent cache volume must not be deleted on Terminate, deleted %s", dp)
		}
	}

	// 2. Fork PR must mount cache read-only and skip DinD cache lease.
	resFork, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-ultra-fork",
		EncodedJITConfig: "jit-2",
		RepoFullName:     "cubetiqlabs/runway",
		IsForkPR:         true,
		Pool: domain.RunnerPool{
			Slug:         "ultra-8",
			VCPU:         4,
			MemoryMB:     4096,
			BuildProfile: "ultra",
			CacheEnabled: true,
			CacheScope:   "repo",
		},
	})
	if err != nil {
		t.Fatalf("Fork ultra Provision failed: %v", err)
	}
	if strings.Contains(resFork.ProviderRef, "d=runway-dind-cache-") {
		t.Fatalf("fork PR must not lease DinD cache, got %q", resFork.ProviderRef)
	}
	forkHC := creates["runner-ultra-fork"]["HostConfig"].(map[string]any)
	hasROCache := false
	for _, b := range forkHC["Binds"].([]any) {
		if strings.HasSuffix(b.(string), ":/runway-cache:ro") {
			hasROCache = true
		}
	}
	if !hasROCache {
		t.Fatalf("expected read-only :/runway-cache:ro for fork PR, got %v", forkHC["Binds"])
	}
	_ = createdVolumes
}

func TestDockerProvisionerFetchLogsDemux(t *testing.T) {
	// Build a multiplexed Docker frame: stream 1 (stdout) + stream 2 (stderr).
	line1 := "2026-11-28T00:00:01Z hello stdout\n"
	line2 := "2026-11-28T00:00:02Z error stderr\n"
	makeFrame := func(stream byte, data string) []byte {
		hdr := []byte{stream, 0, 0, 0, byte(len(data) >> 24), byte(len(data) >> 16), byte(len(data) >> 8), byte(len(data))}
		return append(hdr, []byte(data)...)
	}
	payload := append(makeFrame(1, line1), makeFrame(2, line2)...)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/logs") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	prov := NewDockerProvisioner(ts.URL)
	entries, err := prov.FetchLogs(context.Background(), "cid-1", 100)
	if err != nil {
		t.Fatalf("FetchLogs failed: %v", err)
	}
	if len(entries) != 2 || entries[0].Stream != "stdout" || entries[0].Line != "hello stdout" || entries[1].Stream != "stderr" || entries[1].Level != "error" {
		t.Fatalf("unexpected demuxed log entries: %+v", entries)
	}

	var streamed []domain.RunnerLogEntry
	if err := prov.StreamLogs(context.Background(), "cid-1", func(e domain.RunnerLogEntry) {
		streamed = append(streamed, e)
	}); err != nil {
		t.Fatalf("StreamLogs failed: %v", err)
	}
	if len(streamed) != 2 || streamed[0].Line != "hello stdout" || streamed[1].Stream != "stderr" {
		t.Fatalf("unexpected streamed log entries: %+v", streamed)
	}
}

func TestCacheManagerToolCacheSlotLeasing(t *testing.T) {
	cm := NewCacheManager()
	k1, d1 := cm.AcquireToolCacheSlot("r-abc")
	k2, d2 := cm.AcquireToolCacheSlot("r-abc")
	if d1 == d2 {
		t.Fatalf("expected distinct toolcache dirs for concurrent jobs, both got %q", d1)
	}
	if k1 == k2 {
		t.Fatalf("expected distinct lease keys")
	}
	cm.ReleaseToolCacheSlot(k1)
	k3, d3 := cm.AcquireToolCacheSlot("r-abc")
	if d3 != d1 || k3 != k1 {
		t.Fatalf("expected released slot-0 to be reused, got %q (%q)", d3, k3)
	}
}

func TestDockerProvisionerRunnerNotAutoRemoved(t *testing.T) {
	var autoRemove bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": 2, "MemTotal": int64(4) * 1024 * 1024 * 1024})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			var body struct {
				HostConfig struct {
					AutoRemove bool `json:"AutoRemove"`
				} `json:"HostConfig"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			autoRemove = body.HostConfig.AutoRemove
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid-no-autorm"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/containers/cid-no-autorm/start":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisioner(ts.URL)
	if _, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-logs-preserved",
		EncodedJITConfig: "jit",
		Pool:             domain.RunnerPool{Slug: "test", VCPU: 2, MemoryMB: 1024},
	}); err != nil {
		t.Fatalf("Provision failed: %v", err)
	}
	if autoRemove {
		t.Fatal("expected AutoRemove=false on runner container so exit logs remain fetchable before Terminate")
	}
}

func TestDockerProvisionerCacheInspectAndPrune(t *testing.T) {
	var deletedVolumes []string
	var prunedImages bool
	var prunedBuild bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Images": []map[string]any{
					{"Size": int64(500 * 1024 * 1024)},
					{"Size": int64(300 * 1024 * 1024)},
				},
				"Containers": []map[string]any{
					{"State": "running"},
					{"State": "exited"},
				},
				"Volumes": []map[string]any{
					{"Name": "runway-cache-r-abc", "UsageData": map[string]any{"Size": int64(120 * 1024 * 1024), "RefCount": 0}},
					{"Name": "runway-dind-cache-r-abc-0", "UsageData": map[string]any{"Size": int64(250 * 1024 * 1024), "RefCount": 1}},
					{"Name": "runway-dind-cache-r-abc-1", "UsageData": map[string]any{"Size": int64(80 * 1024 * 1024), "RefCount": 0}},
				},
				"BuildCache": []map[string]any{
					{"Size": int64(64 * 1024 * 1024), "InUse": false},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ContainersDeleted": []string{}, "SpaceReclaimed": int64(0)})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"VolumesDeleted": []string{}, "SpaceReclaimed": int64(0)})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/volumes/"):
			deletedVolumes = append(deletedVolumes, strings.TrimPrefix(r.URL.Path, "/volumes/"))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/images/prune":
			prunedImages = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ImagesDeleted":  []any{map[string]any{"Deleted": "sha256:123"}},
				"SpaceReclaimed": int64(200 * 1024 * 1024),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/build/prune":
			prunedBuild = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"SpaceReclaimed": int64(64 * 1024 * 1024),
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisioner(ts.URL)
	// Lease DinD slot 0 so prune skips it safely; slot 1 remains dormant.
	leasedVol, _ := prov.cache.AcquireDinDCacheSlot("r-abc")
	if leasedVol != "runway-dind-cache-r-abc-0" {
		t.Fatalf("expected slot 0 volume, got %s", leasedVol)
	}
	prov.cache.MarkVolumeHealed("runway-cache-r-abc")

	usage, err := prov.InspectCacheUsage(context.Background())
	if err != nil {
		t.Fatalf("InspectCacheUsage failed: %v", err)
	}
	if usage.BuildCacheMB != 120 || usage.DinDCacheMB != 330 || usage.DockerImagesMB != 800 ||
		usage.DockerBuildCacheMB != 64 || usage.CacheVolumeCount != 3 ||
		usage.ImagesCount != 2 || usage.ContainersRunning != 1 {
		t.Fatalf("unexpected cache usage breakdown: %+v", usage)
	}

	report, err := prov.PruneCache(context.Background(), "all")
	if err != nil {
		t.Fatalf("PruneCache failed: %v", err)
	}
	if report.VolumesRemoved != 2 || report.ImagesRemoved != 1 || !prunedImages || !prunedBuild {
		t.Fatalf("unexpected prune report: %+v", report)
	}
	// 120 + 80 + 200 + 64 = 464 MB freed; leased slot 0 must NOT be deleted.
	if report.FreedMB != 464 {
		t.Fatalf("expected 464 MB freed, got %d", report.FreedMB)
	}
	for _, deleted := range deletedVolumes {
		if deleted == leasedVol {
			t.Fatalf("leased DinD volume %s must not be removed during active job", leasedVol)
		}
	}
	if prov.cache.IsVolumeHealed("runway-cache-r-abc") {
		t.Fatal("expected ForgetVolume to clear healed status on removed build cache volume")
	}
}

func TestBandwidthHelpersAndGVisorAnnotations(t *testing.T) {
	dl, ul := ResolveEffectiveBandwidth(200, 100, 150, 0)
	if dl != 150 || ul != 100 {
		t.Fatalf("expected effective bandwidth (150, 100), got (%d, %d)", dl, ul)
	}
	dl, ul = ResolveEffectiveBandwidth(0, 50, 0, 80)
	if dl != 0 || ul != 50 {
		t.Fatalf("expected effective bandwidth (0, 50), got (%d, %d)", dl, ul)
	}
	if ann := GVisorTBFAnnotations(0); ann != nil {
		t.Fatalf("expected nil annotations when unlimited, got %v", ann)
	}
	ann := GVisorTBFAnnotations(40)
	if ann[GVisorQdiscAnnotation] != "tbf" || ann[GVisorQdiscTBFRateAnnot] != "5000000" || ann[GVisorQdiscTBFBurstAnnot] != "500000" {
		t.Fatalf("unexpected gVisor TBF annotations: %+v", ann)
	}
	payload := map[string]any{
		"HostConfig": map[string]any{
			"Annotations": map[string]string{
				GVisorQdiscAnnotation:      "tbf",
				GVisorQdiscTBFRateAnnot:    "5000000",
				GVisorQdiscTBFBurstAnnot:   "500000",
			},
		},
	}
	if !stripGVisorQdiscAnnotations(payload) {
		t.Fatal("expected stripGVisorQdiscAnnotations to report removal")
	}
	hc := payload["HostConfig"].(map[string]any)
	if _, ok := hc["Annotations"]; ok {
		t.Fatalf("expected empty Annotations map deleted, got %v", hc["Annotations"])
	}
}

func TestDockerProvisionerRepoAndImageCachingAndGVisorFallback(t *testing.T) {
	creates := make([]map[string]any, 0, 6)
	var prunedQueries []string
	var deletedPaths []string
	var rejectedQdiscOnce bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     8,
				"MemTotal": int64(16) * 1024 * 1024 * 1024,
				"Runtimes": map[string]any{"runc": map[string]any{}, "runsc": map[string]any{}},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/volumes/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/create":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": body["Name"]})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			name := r.URL.Query().Get("name")
			if strings.HasPrefix(name, "runner-gvisor-") && !rejectedQdiscOnce {
				hc := body["HostConfig"].(map[string]any)
				if _, ok := hc["Annotations"]; ok {
					rejectedQdiscOnce = true
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"message":"unknown annotation dev.gvisor.flag.qdisc"}`))
					return
				}
			}
			creates = append(creates, body)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid-` + name + `"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wait"):
			_ = json.NewEncoder(w).Encode(map[string]any{"StatusCode": 0})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NetworkSettings": map[string]any{
					"IPAddress":  "172.17.0.5",
					"SandboxKey": "",
					"Networks":   map[string]any{"bridge": map[string]any{"IPAddress": "172.17.0.5"}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/images/prune":
			prunedQueries = append(prunedQueries, r.URL.RawQuery)
			_ = json.NewEncoder(w).Encode(map[string]any{"ImagesDeleted": []any{map[string]any{"Deleted": "sha256:img"}}, "SpaceReclaimed": int64(10 * 1024 * 1024)})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ContainersDeleted": []string{}, "SpaceReclaimed": int64(0)})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"VolumesDeleted": []string{}, "SpaceReclaimed": int64(0)})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/build/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"SpaceReclaimed": int64(0)})
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Volumes": []map[string]any{
					{"Name": "runway-repo-r-leased-0", "UsageData": map[string]any{"Size": int64(50 * 1024 * 1024)}},
					{"Name": "runway-repo-r-idle-0", "UsageData": map[string]any{"Size": int64(30 * 1024 * 1024)}},
				},
			})
		case r.Method == http.MethodDelete:
			deletedPaths = append(deletedPaths, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected docker request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   true,
		SandboxRuntime: "gvisor",
		CacheEnabled:   true,
	})

	// Trusted branch with RepoCacheEnabled + ImageCacheEnabled + bandwidth limits.
	res, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-gvisor-repo",
		EncodedJITConfig: "jit",
		RepoFullName:     "cubetiqlabs/cubis-gh",
		IsForkPR:         false,
		MaxDownloadMbps:  200,
		MaxUploadMbps:    100,
		Pool: domain.RunnerPool{
			Slug:              "fast-4",
			VCPU:              4,
			MemoryMB:          4096,
			BuildProfile:      "fast",
			CacheEnabled:      true,
			CacheScope:        "repo",
			RepoCacheEnabled:  true,
			ImageCacheEnabled: true,
		},
	})
	if err != nil {
		t.Fatalf("Provision failed: %v", err)
	}
	if !rejectedQdiscOnce {
		t.Fatal("expected initial create with gVisor qdisc annotations to retry without them when rejected")
	}
	if !strings.Contains(res.ProviderRef, "r=runway-repo-") {
		t.Fatalf("expected repo cache slot volume in ProviderRef, got %q", res.ProviderRef)
	}
	if !strings.Contains(res.ProviderRef, "d=runway-dind-cache-") {
		t.Fatalf("expected DinD cache volume on fast pool with ImageCacheEnabled, got %q", res.ProviderRef)
	}
	var repoSidecar map[string]any
	for _, body := range creates {
		if img, _ := body["Image"].(string); img == defaultDinDImage {
			repoSidecar = body
			break
		}
	}
	if repoSidecar == nil {
		t.Fatal("expected DinD sidecar payload for repo cache test")
	}
	if ep, ok := repoSidecar["Entrypoint"].([]any); !ok || len(ep) < 3 || !strings.Contains(ep[2].(string), "/home/runner/_work/cubis-gh") {
		t.Fatalf("expected sidecar init script to prepare /home/runner/_work/cubis-gh parent dir, got %v", repoSidecar["Entrypoint"])
	}

	// Verify Terminate releases repo & dind leases without deleting cache volumes.
	if err := prov.Terminate(context.Background(), res.ProviderRef); err != nil {
		t.Fatalf("Terminate failed: %v", err)
	}
	for _, dp := range deletedPaths {
		if strings.Contains(dp, "runway-repo-") || strings.Contains(dp, "runway-dind-cache-") {
			t.Fatalf("Terminate must preserve repo/dind cache volumes, deleted %s", dp)
		}
	}

	// Fork PR must skip repo cache volume even when RepoCacheEnabled is true.
	resFork, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-fork-norepo",
		EncodedJITConfig: "jit",
		RepoFullName:     "cubetiqlabs/cubis-gh",
		IsForkPR:         true,
		Pool: domain.RunnerPool{
			Slug:              "fast-4",
			VCPU:              2,
			MemoryMB:          2048,
			BuildProfile:      "fast",
			CacheEnabled:      true,
			CacheScope:        "repo",
			RepoCacheEnabled:  true,
			ImageCacheEnabled: true,
		},
	})
	if err != nil {
		t.Fatalf("Fork Provision failed: %v", err)
	}
	if strings.Contains(resFork.ProviderRef, "r=runway-repo-") {
		t.Fatalf("fork PR must never mount writable repo cache volume, got %q", resFork.ProviderRef)
	}

	// Verify PruneCache("repo_cache") skips leased repo slots and removes unleased ones.
	leasedRepo, _ := prov.cache.AcquireRepoCacheSlot("r-leased")
	defer prov.cache.ReleaseRepoCacheSlot(leasedRepo)
	deletedPaths = nil
	rep, err := prov.PruneCache(context.Background(), "repo_cache")
	if err != nil {
		t.Fatalf("PruneCache repo_cache failed: %v", err)
	}
	if rep.VolumesRemoved != 1 || rep.FreedMB != 30 {
		t.Fatalf("expected 1 idle repo volume (30 MB) pruned, got %+v", rep)
	}
	// Verify docker_unused uses dangling=false so tagged cached images can be pruned.
	if _, err := prov.PruneCache(context.Background(), "docker_unused"); err != nil {
		t.Fatalf("PruneCache docker_unused failed: %v", err)
	}
	if len(prunedQueries) == 0 || !strings.Contains(prunedQueries[0], "false") {
		t.Fatalf("expected pruneDockerImages query to include dangling=false, got %v", prunedQueries)
	}
}

func TestDockerProvisionerMountpointFallbackAndFullReclaim(t *testing.T) {
	tmpVol := t.TempDir()
	// Write a 2 MiB file to verify mountpoint size fallback when /system/df returns -1 / fails.
	data := make([]byte, 2*1024*1024)
	if err := os.WriteFile(tmpVol+"/cache.bin", data, 0o600); err != nil {
		t.Fatalf("write cache file: %v", err)
	}

	var pruneContainersCalled, pruneVolumesCalled, buildAllCalled, rmContainerVParam bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Volumes": []map[string]any{
					{"Name": "runway-cache-testvol", "Mountpoint": tmpVol, "UsageData": map[string]any{"Size": int64(-1)}},
					{"Name": "runway-work-stale1", "UsageData": map[string]any{"Size": int64(5 * 1024 * 1024)}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/prune":
			pruneContainersCalled = true
			_ = json.NewEncoder(w).Encode(map[string]any{"ContainersDeleted": []string{"c1"}, "SpaceReclaimed": int64(3 * 1024 * 1024)})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/prune":
			pruneVolumesCalled = true
			_ = json.NewEncoder(w).Encode(map[string]any{"VolumesDeleted": []string{"anon1"}, "SpaceReclaimed": int64(4 * 1024 * 1024)})
		case r.Method == http.MethodPost && r.URL.Path == "/images/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ImagesDeleted": []any{map[string]any{"Deleted": "sha256:x"}}, "SpaceReclaimed": int64(1 * 1024 * 1024)})
		case r.Method == http.MethodPost && r.URL.Path == "/build/prune":
			if r.URL.Query().Get("all") == "true" {
				buildAllCalled = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"SpaceReclaimed": int64(1 * 1024 * 1024)})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/volumes/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
			if r.URL.Query().Get("v") == "1" {
				rmContainerVParam = true
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisioner(ts.URL)
	usage, err := prov.InspectCacheUsage(context.Background())
	if err != nil {
		t.Fatalf("InspectCacheUsage with mountpoint fallback failed: %v", err)
	}
	if usage.BuildCacheMB < 7 || usage.CacheVolumeCount != 2 {
		t.Fatalf("expected BuildCacheMB >= 7 (2MB mountpoint + 5MB work vol) and 2 vols, got %+v", usage)
	}

	rep, err := prov.PruneCache(context.Background(), "all")
	if err != nil {
		t.Fatalf("PruneCache failed: %v", err)
	}
	if !pruneContainersCalled || !pruneVolumesCalled || !buildAllCalled {
		t.Fatalf("expected containers/prune, volumes/prune, and build/prune?all=true called; got c=%v v=%v b=%v", pruneContainersCalled, pruneVolumesCalled, buildAllCalled)
	}
	// 3MB containers + 2MB runway-cache + 5MB runway-work + 1MB images + 4MB anon volumes + 1MB buildkit >= 16MB
	if rep.VolumesRemoved != 3 || rep.FreedMB < 16 {
		t.Fatalf("expected 3 volumes removed and >=16 MB freed, got %+v", rep)
	}

	if err := prov.removeContainer(context.Background(), "cid-123"); err != nil {
		t.Fatalf("removeContainer failed: %v", err)
	}
	if !rmContainerVParam {
		t.Fatal("expected removeContainer to pass v=1 so anonymous DinD volumes are deleted")
	}
}

func TestDockerProvisionerWorkVolumePermissions(t *testing.T) {
	// 1. Direct local mountpoint helper creates expected dirs non-recursively with 0777 mode.
	workDir := filepath.Join(t.TempDir(), "work-mount")
	nestedDir := filepath.Join(workDir, "cubis-gh", "nested")
	if err := os.MkdirAll(nestedDir, 0o700); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	nestedFile := filepath.Join(nestedDir, "keep.txt")
	if err := os.WriteFile(nestedFile, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write nested file: %v", err)
	}
	if err := prepareLocalWorkMountpoint(workDir, "cubis-gh"); err != nil {
		t.Fatalf("prepareLocalWorkMountpoint failed: %v", err)
	}
	for _, sub := range []string{"", "_temp", "_tool", "_actions", "cubis-gh"} {
		target := filepath.Join(workDir, sub)
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("expected %s to exist: %v", target, err)
		}
		if info.Mode().Perm() != 0o777 {
			t.Fatalf("expected %s mode 0777, got %o", target, info.Mode().Perm())
		}
	}
	nestedInfo, err := os.Stat(nestedFile)
	if err != nil {
		t.Fatalf("stat nestedFile: %v", err)
	}
	if nestedInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected prepareLocalWorkMountpoint not to recurse into repo files, got mode %o", nestedInfo.Mode().Perm())
	}

	// 2. Local mountpoint fast path skips spawning an init container when Docker reports Mountpoint.
	fastDir := filepath.Join(t.TempDir(), "fast-mount")
	if err := os.MkdirAll(fastDir, 0o700); err != nil {
		t.Fatalf("mkdir fastDir: %v", err)
	}
	fastServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/volumes/runway-work-fast":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Name":       "runway-work-fast",
				"Mountpoint": fastDir,
			})
		default:
			t.Fatalf("unexpected docker request on fast mountpoint path: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer fastServer.Close()

	fastProv := NewDockerProvisioner(fastServer.URL)
	fastProv.ensureWorkVolumePermissions(context.Background(), defaultRunnerImage, "runway-work-fast", "cubis-gh")
	if info, statErr := os.Stat(filepath.Join(fastDir, "_temp")); statErr != nil || info.Mode().Perm() != 0o777 {
		t.Fatalf("expected fastDir/_temp with mode 0777, err=%v info=%v", statErr, info)
	}

	// 3. Fallback init container completes wait BEFORE DinD sidecar and runner containers start,
	// and non-DinD ultra + repo cache mounts runway-work-* before runway-repo-* without _temp tmpfs.
	var events []string
	creates := make(map[string]map[string]any)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     8,
				"MemTotal": int64(16) * 1024 * 1024 * 1024,
				"Runtimes": map[string]any{"runc": map[string]any{}},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/volumes/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/create":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": req["Name"]})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			name := r.URL.Query().Get("name")
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			creates[name] = req
			events = append(events, "create:"+name)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "id-" + name})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/start")
			events = append(events, "start:"+id)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wait"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/wait")
			events = append(events, "wait:"+id)
			_ = json.NewEncoder(w).Encode(map[string]any{"StatusCode": 0})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"State": map[string]any{"Running": true},
				"NetworkSettings": map[string]any{
					"IPAddress": "172.17.0.8",
					"Networks": map[string]any{
						"bridge": map[string]any{"IPAddress": "172.17.0.8"},
					},
				},
			})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected Docker API request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	dindProv := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   true,
		SandboxRuntime: "runc",
		CacheEnabled:   true,
	})
	_, err = dindProv.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-sync-dind",
		EncodedJITConfig: "jit-secret",
		RepoFullName:     "cubetiqlabs/cubis-gh",
		Pool: domain.RunnerPool{
			Slug:             "fast-4",
			VCPU:             4,
			MemoryMB:         4096,
			BuildProfile:     "ultra",
			CacheEnabled:     true,
			CacheScope:       "repo",
			RepoCacheEnabled: true,
		},
	})
	if err != nil {
		t.Fatalf("IsolatedDinD Provision failed: %v", err)
	}

	idxInitWait, idxSidecarCreate, idxRunnerCreate := -1, -1, -1
	var workInitPayload map[string]any
	for i, ev := range events {
		if strings.HasPrefix(ev, "wait:id-runway-work-init-") {
			idxInitWait = i
		}
		if strings.HasPrefix(ev, "create:runway-dind-") && idxSidecarCreate == -1 {
			idxSidecarCreate = i
		}
		if ev == "create:runner-sync-dind" {
			idxRunnerCreate = i
		}
	}
	for name, payload := range creates {
		if strings.HasPrefix(name, "runway-work-init-") {
			workInitPayload = payload
			break
		}
	}
	if workInitPayload == nil {
		t.Fatal("expected synchronous runway-work-init container payload")
	}
	if user, _ := workInitPayload["User"].(string); user != "0:0" {
		t.Fatalf("expected runway-work-init User=0:0, got %v", workInitPayload["User"])
	}
	if cmdList, ok := workInitPayload["Cmd"].([]any); !ok || len(cmdList) == 0 || !strings.Contains(cmdList[0].(string), "/work/_temp") || !strings.Contains(cmdList[0].(string), "/work/cubis-gh") {
		t.Fatalf("expected runway-work-init Cmd to prepare _temp and repo parent dir, got %v", workInitPayload["Cmd"])
	}
	if idxInitWait == -1 || idxSidecarCreate == -1 || idxRunnerCreate == -1 {
		t.Fatalf("missing expected lifecycle events, got %v", events)
	}
	if !(idxInitWait < idxSidecarCreate && idxSidecarCreate < idxRunnerCreate) {
		t.Fatalf("expected work-init wait (%d) < sidecar create (%d) < runner create (%d); events=%v", idxInitWait, idxSidecarCreate, idxRunnerCreate, events)
	}

	// Non-DinD ultra pool with RepoCacheEnabled must also prepare work volume before repo bind and omit _temp tmpfs.
	events = nil
	creates = make(map[string]map[string]any)
	nonDinDProv := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   false,
		SandboxRuntime: "runc",
		CacheEnabled:   true,
	})
	nonDinDRes, err := nonDinDProv.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-nondind-ultra",
		EncodedJITConfig: "jit-secret",
		RepoFullName:     "cubetiqlabs/cubis-gh",
		Pool: domain.RunnerPool{
			Slug:             "ultra-4",
			VCPU:             4,
			MemoryMB:         4096,
			BuildProfile:     "ultra",
			CacheEnabled:     true,
			CacheScope:       "repo",
			RepoCacheEnabled: true,
		},
	})
	if err != nil {
		t.Fatalf("Non-DinD Provision failed: %v", err)
	}
	if !strings.Contains(nonDinDRes.ProviderRef, "v=runway-work-") {
		t.Fatalf("expected non-DinD repo cache pod to own runway-work-* volume in ProviderRef, got %q", nonDinDRes.ProviderRef)
	}
	nonDinDReq := creates["runner-nondind-ultra"]
	if nonDinDReq == nil {
		t.Fatal("expected non-DinD runner payload")
	}
	nonDinDHC := nonDinDReq["HostConfig"].(map[string]any)
	tmpfsMap, _ := nonDinDHC["Tmpfs"].(map[string]any)
	if _, hasWorkTempTmpfs := tmpfsMap["/home/runner/_work/_temp"]; hasWorkTempTmpfs {
		t.Fatalf("expected /home/runner/_work/_temp to not be mounted as root sticky tmpfs, got %v", tmpfsMap)
	}
	if _, hasTmpTmpfs := tmpfsMap["/tmp"]; !hasTmpTmpfs {
		t.Fatalf("expected /tmp tmpfs on ultra pool, got %v", tmpfsMap)
	}
	var workIdx, repoIdx = -1, -1
	for i, rawBind := range nonDinDHC["Binds"].([]any) {
		b := rawBind.(string)
		if strings.HasSuffix(b, ":/home/runner/_work") {
			workIdx = i
		}
		if strings.HasSuffix(b, ":/home/runner/_work/cubis-gh/cubis-gh") {
			repoIdx = i
		}
	}
	if workIdx == -1 || repoIdx == -1 || workIdx >= repoIdx {
		t.Fatalf("expected /home/runner/_work bind (%d) before /home/runner/_work/cubis-gh/cubis-gh bind (%d), got %v", workIdx, repoIdx, nonDinDHC["Binds"])
	}
}

func TestDockerProvisionerReapOrphanedContainers(t *testing.T) {
	now := time.Now().Unix()
	var deleted []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "exited-runner", "Names": []string{"/runner-old"}, "State": "exited", "Created": now - 200, "Labels": map[string]string{"runway.managed": "true", "runway.role": "runner", "runway.runner_id": "r1"}},
				{"Id": "orphan-dind", "Names": []string{"/runway-dind-gone"}, "State": "running", "Created": now - 120, "Labels": map[string]string{"runway.managed": "true", "runway.role": "sidecar", "runway.runner_id": "gone"}},
				{"Id": "fresh-dind", "Names": []string{"/runway-dind-new"}, "State": "running", "Created": now - 10, "Labels": map[string]string{"runway.managed": "true", "runway.role": "sidecar", "runway.runner_id": "starting"}},
				{"Id": "active-dind", "Names": []string{"/runway-dind-alive"}, "State": "running", "Created": now - 300, "Labels": map[string]string{"runway.managed": "true", "runway.role": "sidecar", "runway.runner_id": "alive"}},
				{"Id": "active-runner", "Names": []string{"/runner-alive"}, "State": "running", "Created": now - 290, "Labels": map[string]string{"runway.managed": "true", "runway.role": "runner", "runway.runner_id": "alive"}},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/containers/"))
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisioner(ts.URL)
	removed := prov.ReapOrphanedContainers(context.Background())
	if removed != 2 {
		t.Fatalf("expected 2 containers reaped (exited-runner + orphan-dind), got %d (deleted=%v)", removed, deleted)
	}
	joined := strings.Join(deleted, ",")
	if !strings.Contains(joined, "exited-runner") || !strings.Contains(joined, "orphan-dind") {
		t.Fatalf("expected exited-runner and orphan-dind deleted, got %v", deleted)
	}
	if strings.Contains(joined, "fresh-dind") || strings.Contains(joined, "active-dind") || strings.Contains(joined, "active-runner") {
		t.Fatalf("must preserve fresh and active containers, deleted=%v", deleted)
	}
}

func TestDockerProvisionerHostCacheAndSharedGitObjects(t *testing.T) {
	cacheDir := t.TempDir()
	creates := make(map[string]map[string]any)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     8,
				"MemTotal": int64(16) * 1024 * 1024 * 1024,
				"Runtimes": map[string]any{"runc": map[string]any{}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			name := r.URL.Query().Get("name")
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			creates[name] = req
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "id-" + name})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NetworkSettings": map[string]any{
					"IPAddress": "172.17.0.12",
					"Networks": map[string]any{
						"bridge": map[string]any{"IPAddress": "172.17.0.12"},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			_ = json.NewEncoder(w).Encode(map[string]any{"Images": []any{}, "Volumes": []any{}, "Containers": []any{}, "BuildCache": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected docker request (host cache mode should not create docker volumes): %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		IsolatedDinD:   true,
		SandboxRuntime: "runc",
		CacheEnabled:   true,
		CacheDir:       cacheDir,
	})
	runnerID := uuid.New()
	res, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         runnerID,
		RunnerName:       "runner-host-cache",
		EncodedJITConfig: "jit",
		RepoFullName:     "cubetiqlabs/cubis-gh",
		Pool: domain.RunnerPool{
			Slug:              "ultra-8",
			VCPU:              4,
			MemoryMB:          4096,
			BuildProfile:      "ultra",
			CacheEnabled:      true,
			CacheScope:        "repo",
			RepoCacheEnabled:  true,
			ImageCacheEnabled: true,
		},
	})
	if err != nil {
		t.Fatalf("Provision with host CacheDir failed: %v", err)
	}

	runnerReq := creates["runner-host-cache"]
	if runnerReq == nil {
		t.Fatal("missing runner container payload")
	}
	runnerLabels := runnerReq["Labels"].(map[string]any)
	if runnerLabels["runway.role"] != "runner" {
		t.Fatalf("expected runway.role=runner, got %v", runnerLabels["runway.role"])
	}
	hc := runnerReq["HostConfig"].(map[string]any)
	var workIdx, repoIdx, gitObjIdx, buildIdx = -1, -1, -1, -1
	var repoHostDir, gitObjHostDir, workHostDir string
	for i, rawBind := range hc["Binds"].([]any) {
		src, dst, _ := strings.Cut(rawBind.(string), ":")
		switch {
		case dst == "/runway-cache":
			buildIdx = i
		case dst == "/home/runner/_work":
			workIdx = i
			workHostDir = src
		case dst == "/home/runner/_work/cubis-gh/cubis-gh":
			repoIdx = i
			repoHostDir = src
		case strings.HasPrefix(dst, "/runway-git-objects/"):
			gitObjIdx = i
			gitObjHostDir = src
		}
	}
	if buildIdx == -1 || workIdx == -1 || repoIdx == -1 || gitObjIdx == -1 || workIdx >= repoIdx {
		t.Fatalf("unexpected runner binds: %v", hc["Binds"])
	}

	var envList []string
	for _, e := range runnerReq["Env"].([]any) {
		envList = append(envList, e.(string))
	}
	var hasGitObjEnv, hasAlternatesEnv bool
	for _, e := range envList {
		if strings.HasPrefix(e, "RUNWAY_GIT_OBJECTS_DIR=/runway-git-objects/") {
			hasGitObjEnv = true
		}
		if strings.HasPrefix(e, "GIT_ALTERNATE_OBJECT_DIRECTORIES=/runway-git-objects/") {
			hasAlternatesEnv = true
		}
	}
	if !hasGitObjEnv || !hasAlternatesEnv {
		t.Fatalf("expected RUNWAY_GIT_OBJECTS_DIR and GIT_ALTERNATE_OBJECT_DIRECTORIES in env, got %v", envList)
	}

	var sidecarReq map[string]any
	for name, body := range creates {
		if strings.HasPrefix(name, "runway-dind-") {
			sidecarReq = body
			break
		}
	}
	if sidecarReq == nil {
		t.Fatal("missing DinD sidecar payload")
	}
	sidecarLabels := sidecarReq["Labels"].(map[string]any)
	if sidecarLabels["runway.role"] != "sidecar" {
		t.Fatalf("expected sidecar runway.role=sidecar, got %v", sidecarLabels["runway.role"])
	}
	shc := sidecarReq["HostConfig"].(map[string]any)
	var hasHostDinDBind bool
	for _, rawBind := range shc["Binds"].([]any) {
		b := rawBind.(string)
		if strings.HasPrefix(b, cacheDir) && strings.HasSuffix(b, ":/var/lib/docker") {
			hasHostDinDBind = true
		}
	}
	if !hasHostDinDBind {
		t.Fatalf("expected sidecar /var/lib/docker bind-mounted from CacheDir, got %v", shc["Binds"])
	}

	// Simulate pack/idx files written by git fetch and verify zero-copy hardlink sync on Terminate.
	packDir := filepath.Join(repoHostDir, ".git", "objects", "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatalf("mkdir packDir: %v", err)
	}
	srcPack := filepath.Join(packDir, "pack-test123.pack")
	srcIdx := filepath.Join(packDir, "pack-test123.idx")
	data := make([]byte, 2*1024*1024)
	if err := os.WriteFile(srcPack, data, 0o644); err != nil {
		t.Fatalf("write pack: %v", err)
	}
	if err := os.WriteFile(srcIdx, []byte("idx"), 0o644); err != nil {
		t.Fatalf("write idx: %v", err)
	}

	usage, err := prov.InspectCacheUsage(context.Background())
	if err != nil {
		t.Fatalf("InspectCacheUsage failed: %v", err)
	}
	if usage.RepoCacheMB < 2 || usage.CacheVolumeCount < 4 {
		t.Fatalf("expected host cache usage reported (RepoCacheMB>=2, vols>=4), got %+v", usage)
	}

	if err := prov.Terminate(context.Background(), res.ProviderRef); err != nil {
		t.Fatalf("Terminate failed: %v", err)
	}
	dstPack := filepath.Join(gitObjHostDir, "objects", "pack", "pack-test123.pack")
	dstIdx := filepath.Join(gitObjHostDir, "objects", "pack", "pack-test123.idx")
	fiSrc, err1 := os.Stat(srcPack)
	fiDst, err2 := os.Stat(dstPack)
	if err1 != nil || err2 != nil || !os.SameFile(fiSrc, fiDst) {
		t.Fatalf("expected zero-copy hardlink for pack file: err1=%v err2=%v same=%v", err1, err2, err1 == nil && err2 == nil && os.SameFile(fiSrc, fiDst))
	}
	if _, err := os.Stat(dstIdx); err != nil {
		t.Fatalf("expected synced idx file %s: %v", dstIdx, err)
	}
	if _, err := os.Stat(workHostDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral host work dir %s removed on Terminate, err=%v", workHostDir, err)
	}
}

func TestDockerProvisionerEnforceCacheBudgetLRU(t *testing.T) {
	cacheDir := t.TempDir()
	mkSizedDir := func(rel string, mb int, age time.Duration) string {
		p := filepath.Join(cacheDir, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		buf := make([]byte, mb*1024*1024)
		if err := os.WriteFile(filepath.Join(p, "data.bin"), buf, 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		ts := time.Now().UTC().Add(-age)
		marker := filepath.Join(p, hostLastUsedMarker)
		_ = os.WriteFile(marker, []byte{}, 0o666)
		_ = os.Chtimes(marker, ts, ts)
		_ = os.Chtimes(p, ts, ts)
		return p
	}

	dindLeased := mkSizedDir("dind/scope/slot-0", 2, 10*time.Hour)
	dindOldest := mkSizedDir("dind/scope/slot-1", 2, 8*time.Hour)
	dindNewer := mkSizedDir("dind/scope/slot-2", 2, 2*time.Hour)
	repoSlot := mkSizedDir("repos/rkey/slot-0", 2, 6*time.Hour)
	staleWork := mkSizedDir("work/stale1", 1, 15*time.Minute)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ContainersDeleted": []string{}, "SpaceReclaimed": int64(0)})
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/build/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"SpaceReclaimed": int64(0)})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"VolumesDeleted": []string{}, "SpaceReclaimed": int64(0)})
		case r.Method == http.MethodPost && r.URL.Path == "/images/prune":
			t.Fatalf("must not prune images when disk high-water is not exceeded")
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		CacheEnabled: true,
		CacheDir:     cacheDir,
	})
	// Lease dind slot-0 so LRU GC skips it.
	leased, _ := prov.cache.AcquireDinDCacheSlot("scope")
	defer prov.cache.ReleaseDinDCacheSlot(leased)

	// Remaining total after staleWork eviction is 8 MB; MaxBytes=7 MB -> target 5.6 MB -> must evict ~2.4 MB (both unleased DinD slots = 4 MB, keeping repoSlot and leased slot-0).
	rep, err := prov.EnforceCacheBudget(context.Background(), CacheBudgetOptions{
		MaxBytes:         7 * 1024 * 1024,
		DiskHighWaterPct: 101,
	})
	if err != nil {
		t.Fatalf("EnforceCacheBudget failed: %v", err)
	}
	if rep.Scope != "auto_lru" || rep.VolumesRemoved < 3 {
		t.Fatalf("expected auto_lru report with >=3 entries removed, got %+v", rep)
	}
	if _, err := os.Stat(staleWork); !os.IsNotExist(err) {
		t.Fatalf("expected stale work dir removed, err=%v", err)
	}
	if _, err := os.Stat(dindLeased); err != nil {
		t.Fatalf("leased DinD slot must never be evicted: %v", err)
	}
	if _, err := os.Stat(dindOldest); !os.IsNotExist(err) {
		t.Fatalf("expected oldest unleased DinD slot evicted, err=%v", err)
	}
	if _, err := os.Stat(dindNewer); !os.IsNotExist(err) {
		t.Fatalf("expected second unleased DinD slot evicted to hit 80%% target, err=%v", err)
	}
	if _, err := os.Stat(repoSlot); err != nil {
		t.Fatalf("expected repo slot preserved once DinD eviction satisfied budget: %v", err)
	}
}

func TestDockerProvisionerHostDockerModeGVisorFallbackAndHostWorkPath(t *testing.T) {
	cacheDir := t.TempDir()
	var captured map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"NCPU":     8,
				"MemTotal": int64(16) * 1024 * 1024 * 1024,
				"Runtimes": map[string]any{"runc": map[string]any{}, "runsc": map[string]any{}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			_ = json.NewDecoder(r.Body).Decode(&captured)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid-host-1"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected docker request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		MountDockerSocket: true,
		SandboxRuntime:    "gvisor",
		CacheEnabled:      true,
		CacheDir:          cacheDir,
		RunnerDNS:         []string{"1.1.1.1"},
	})
	// Build a realistic GitHub JIT config with UTF-8 BOM on .runner plus immutable credential entries.
	rawRunner := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"agentId":42,"agentName":"runner-host-mode","workFolder":"_work"}`)...)
	const origCreds = "Y3JlZHMtYnl0ZXMtMQ=="
	const origRSA = "cnNhLWJ5dGVzLTI="
	jitMap := map[string]string{
		".runner":                 base64.StdEncoding.EncodeToString(rawRunner),
		".credentials":            origCreds,
		".credentials_rsaparams":  origRSA,
	}
	jitOuter, err := json.Marshal(jitMap)
	if err != nil {
		t.Fatalf("marshal jitMap: %v", err)
	}
	encodedJIT := base64.StdEncoding.EncodeToString(jitOuter)

	if got := rewriteJITConfigWorkFolder("jit", "/tmp/w"); got != "jit" {
		t.Fatalf("expected invalid JIT config returned unchanged, got %q", got)
	}
	if strings.Contains(defaultRunnerCmd, `ln -sfn "${RUNWAY_HOST_WORK_DIR}" /home/runner/_work`) {
		t.Fatal("defaultRunnerCmd must not symlink /home/runner/_work (breaks actions/checkout includeIf.gitdir auth)")
	}

	res, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runner-host-mode",
		EncodedJITConfig: encodedJIT,
		RepoFullName:     "cubetiqlabs/myrepo",
		Pool: domain.RunnerPool{
			Slug:             "ultra-8",
			VCPU:             4,
			MemoryMB:         4096,
			BuildProfile:     "ultra",
			CacheEnabled:     true,
			CacheScope:       "repo",
			RepoCacheEnabled: true,
			SandboxMode:      "gvisor",
		},
	})
	if err != nil {
		t.Fatalf("Provision host docker mode failed: %v", err)
	}

	hc := captured["HostConfig"].(map[string]any)
	if rt, ok := hc["Runtime"]; ok && rt != "" {
		t.Fatalf("expected Runtime omitted/runc fallback in host Docker mode (got %v)", rt)
	}
	if hc["NetworkMode"] != "host" {
		t.Fatalf("expected NetworkMode=host, got %v", hc["NetworkMode"])
	}
	if _, hasDNS := hc["Dns"]; hasDNS {
		t.Fatalf("expected Dns omitted when NetworkMode=host, got %v", hc["Dns"])
	}

	var hasSockBind, hasSamePathWorkBind, hasGitObjBind bool
	var workHostDir, gitObjHostDir string
	for _, rawBind := range hc["Binds"].([]any) {
		src, dst, _ := strings.Cut(rawBind.(string), ":")
		switch {
		case dst == "/var/run/docker.sock":
			hasSockBind = true
		case src == dst && strings.HasPrefix(src, filepath.Join(cacheDir, "work")):
			hasSamePathWorkBind = true
			workHostDir = src
		case strings.HasPrefix(dst, "/runway-git-objects/"):
			hasGitObjBind = true
			gitObjHostDir = src
		}
	}
	if !hasSockBind || !hasSamePathWorkBind || !hasGitObjBind {
		t.Fatalf("unexpected binds in host docker mode (sock=%v sameWork=%v gitObj=%v): %v", hasSockBind, hasSamePathWorkBind, hasGitObjBind, hc["Binds"])
	}

	var envList []string
	for _, e := range captured["Env"].([]any) {
		envList = append(envList, e.(string))
	}
	if !containsString(envList, "DOCKER_HOST=unix:///var/run/docker.sock") {
		t.Fatalf("expected DOCKER_HOST=unix:///var/run/docker.sock, got %v", envList)
	}
	if !containsString(envList, "RUNWAY_HOST_WORK_DIR="+workHostDir) {
		t.Fatalf("expected RUNWAY_HOST_WORK_DIR=%s, got %v", workHostDir, envList)
	}
	var gotJIT string
	for _, e := range envList {
		if strings.HasPrefix(e, "ENCODED_JIT_CONFIG=") {
			gotJIT = strings.TrimPrefix(e, "ENCODED_JIT_CONFIG=")
			break
		}
	}
	decodedOuter, err := base64.StdEncoding.DecodeString(gotJIT)
	if err != nil {
		t.Fatalf("decode rewritten ENCODED_JIT_CONFIG: %v", err)
	}
	var decodedFiles map[string]string
	if err := json.Unmarshal(decodedOuter, &decodedFiles); err != nil {
		t.Fatalf("unmarshal rewritten JIT map: %v", err)
	}
	if decodedFiles[".credentials"] != origCreds || decodedFiles[".credentials_rsaparams"] != origRSA {
		t.Fatalf("expected credential entries untouched, got %+v", decodedFiles)
	}
	decodedRunner, err := base64.StdEncoding.DecodeString(decodedFiles[".runner"])
	if err != nil {
		t.Fatalf("decode rewritten .runner: %v", err)
	}
	var decodedRunnerCfg map[string]any
	if err := json.Unmarshal(decodedRunner, &decodedRunnerCfg); err != nil {
		t.Fatalf("unmarshal rewritten .runner: %v", err)
	}
	if decodedRunnerCfg["workFolder"] != workHostDir {
		t.Fatalf("expected .runner workFolder=%q, got %v", workHostDir, decodedRunnerCfg["workFolder"])
	}
	var hasAlt bool
	for _, e := range envList {
		if strings.HasPrefix(e, "GIT_ALTERNATE_OBJECT_DIRECTORIES=/runway-git-objects/") {
			hasAlt = true
		}
	}
	if !hasAlt {
		t.Fatalf("expected GIT_ALTERNATE_OBJECT_DIRECTORIES in env, got %v", envList)
	}

	// Simulate checkout writing a pack/idx into <workHostDir>/myrepo/myrepo/.git/objects/pack and verify sync on Terminate.
	packDir := filepath.Join(workHostDir, "myrepo", "myrepo", ".git", "objects", "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatalf("mkdir packDir: %v", err)
	}
	srcPack := filepath.Join(packDir, "pack-host123.pack")
	if err := os.WriteFile(srcPack, []byte("packdata"), 0o644); err != nil {
		t.Fatalf("write pack: %v", err)
	}
	if err := prov.Terminate(context.Background(), res.ProviderRef); err != nil {
		t.Fatalf("Terminate failed: %v", err)
	}
	dstPack := filepath.Join(gitObjHostDir, "objects", "pack", "pack-host123.pack")
	if _, err := os.Stat(dstPack); err != nil {
		t.Fatalf("expected pack synced into shared git object store %s: %v", dstPack, err)
	}
	if _, err := os.Stat(workHostDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral host work dir %s removed on Terminate, err=%v", workHostDir, err)
	}
}

func TestDockerProvisionerHostSharedAssetsAcrossReposAndForkIsolation(t *testing.T) {
	cacheDir := t.TempDir()
	var capturedCreates []map[string]any

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": 4, "MemTotal": int64(8) * 1024 * 1024 * 1024})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			capturedCreates = append(capturedCreates, body)
			w.WriteHeader(http.StatusCreated)
			id := "cid-" + string(rune('a'+len(capturedCreates)-1))
			_, _ = w.Write([]byte(`{"Id":"` + id + `"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}, "Images": []any{}, "BuildCache": []any{}, "Containers": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ContainersDeleted": []any{}, "SpaceReclaimed": 0})
		case r.Method == http.MethodPost && r.URL.Path == "/images/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ImagesDeleted": []any{}, "SpaceReclaimed": 0})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"VolumesDeleted": []any{}, "SpaceReclaimed": 0})
		case r.Method == http.MethodPost && r.URL.Path == "/build/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"SpaceReclaimed": 0})
		default:
			t.Fatalf("unexpected docker request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		MountDockerSocket: true,
		CacheEnabled:      true,
		CacheDir:          cacheDir,
		SandboxRuntime:    "none",
	})

	pool := domain.RunnerPool{
		Slug:           "runway-ubuntu-4vcpu",
		ContainerImage: "ghcr.io/cubetiqlabs/runway-runner:latest",
		VCPU:           2,
		MemoryMB:       2048,
		CacheEnabled:   true,
		CacheScope:     "repo",
	}

	// 1. Provision Repo A (trusted).
	resA, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runway-a",
		EncodedJITConfig: "jit-a",
		RepoFullName:     "org/repo-a",
		Pool:             pool,
	})
	if err != nil {
		t.Fatalf("provision repo A: %v", err)
	}
	createA := capturedCreates[0]
	envA := toStringSlice(createA["Env"])
	bindsA := toStringSlice(createA["HostConfig"].(map[string]any)["Binds"])
	if !containsString(envA, "PLAYWRIGHT_BROWSERS_PATH=/runway-playwright") {
		t.Fatalf("expected PLAYWRIGHT_BROWSERS_PATH for repo A, got %v", envA)
	}
	if !containsString(envA, "RUNWAY_SHARED_RUSTUP_DIR=/runway-cache/rustup/slot-0") {
		t.Fatalf("expected RUNWAY_SHARED_RUSTUP_DIR for repo A, got %v", envA)
	}
	if !containsString(bindsA, filepath.Join(cacheDir, "shared", "playwright")+":/runway-playwright") {
		t.Fatalf("expected /runway-playwright bind for repo A, got %v", bindsA)
	}
	// Verify defaultRunnerCmd syntax with the new RUNWAY_SHARED_RUSTUP_DIR wiring.
	cmdA := toStringSlice(createA["Cmd"])
	if len(cmdA) != 1 || !strings.Contains(cmdA[0], "RUNWAY_SHARED_RUSTUP_DIR") {
		t.Fatalf("expected RUNWAY_SHARED_RUSTUP_DIR in runner cmd")
	}
	if out, err := exec.Command("sh", "-n", "-c", cmdA[0]).CombinedOutput(); err != nil {
		t.Fatalf("defaultRunnerCmd failed POSIX sh -n syntax check: %v (%s)", err, string(out))
	}

	// Simulate Repo A installing Go in toolcache, a pinned Rust toolchain, and a Playwright browser.
	scopeA := prov.cache.ScopeKey(pool.Slug, "org/repo-a", "repo")
	goDirA := filepath.Join(cacheDir, "build", scopeA, "toolcache", "slot-0", "go", "1.27.5", "x64")
	if err := os.MkdirAll(goDirA, 0o755); err != nil {
		t.Fatalf("mkdir goDirA: %v", err)
	}
	goFileA := filepath.Join(goDirA, "go")
	if err := os.WriteFile(goFileA, make([]byte, 2048), 0o755); err != nil {
		t.Fatalf("write goFileA: %v", err)
	}
	if err := os.WriteFile(goDirA+".complete", []byte("ok"), 0o644); err != nil {
		t.Fatalf("write go complete: %v", err)
	}
	tcDirA := filepath.Join(cacheDir, "build", scopeA, "rustup", "slot-0", "toolchains", "1.100.0-x86_64-unknown-linux-gnu", "bin")
	if err := os.MkdirAll(tcDirA, 0o755); err != nil {
		t.Fatalf("mkdir tcDirA: %v", err)
	}
	rustcA := filepath.Join(tcDirA, "rustc")
	if err := os.WriteFile(rustcA, make([]byte, 2048), 0o755); err != nil {
		t.Fatalf("write rustcA: %v", err)
	}
	pwChromium := filepath.Join(cacheDir, "shared", "playwright", "chromium-1148")
	if err := os.MkdirAll(pwChromium, 0o755); err != nil {
		t.Fatalf("mkdir pwChromium: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pwChromium, "chrome"), make([]byte, 1024), 0o755); err != nil {
		t.Fatalf("write chrome: %v", err)
	}

	if err := prov.Terminate(context.Background(), resA.ProviderRef); err != nil {
		t.Fatalf("terminate repo A: %v", err)
	}

	// 2. Provision Repo B (different repo) and verify zero-copy hardlink pre-seeding.
	resB, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runway-b",
		EncodedJITConfig: "jit-b",
		RepoFullName:     "org/repo-b",
		Pool:             pool,
	})
	if err != nil {
		t.Fatalf("provision repo B: %v", err)
	}
	defer func() { _ = prov.Terminate(context.Background(), resB.ProviderRef) }()

	scopeB := prov.cache.ScopeKey(pool.Slug, "org/repo-b", "repo")
	goFileB := filepath.Join(cacheDir, "build", scopeB, "toolcache", "slot-0", "go", "1.27.5", "x64", "go")
	infoGoA, err := os.Stat(goFileA)
	if err != nil {
		t.Fatalf("stat goFileA: %v", err)
	}
	infoGoB, err := os.Stat(goFileB)
	if err != nil {
		t.Fatalf("stat seeded goFileB: %v", err)
	}
	if !os.SameFile(infoGoA, infoGoB) {
		t.Fatalf("expected repo B toolcache seeded via zero-copy hardlink from repo A")
	}

	rustcB := filepath.Join(cacheDir, "build", scopeB, "rustup", "slot-0", "toolchains", "1.100.0-x86_64-unknown-linux-gnu", "bin", "rustc")
	infoRustA, err := os.Stat(rustcA)
	if err != nil {
		t.Fatalf("stat rustcA: %v", err)
	}
	infoRustB, err := os.Stat(rustcB)
	if err != nil {
		t.Fatalf("stat seeded rustcB: %v", err)
	}
	if !os.SameFile(infoRustA, infoRustB) {
		t.Fatalf("expected repo B rustup toolchain seeded via zero-copy hardlink from repo A")
	}

	// 3. Fork PR must NEVER receive shared mounts or RUNWAY_SHARED_RUSTUP_DIR.
	resFork, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runway-fork",
		EncodedJITConfig: "jit-fork",
		RepoFullName:     "org/repo-b",
		IsForkPR:         true,
		Pool:             pool,
	})
	if err != nil {
		t.Fatalf("provision fork PR: %v", err)
	}
	defer func() { _ = prov.Terminate(context.Background(), resFork.ProviderRef) }()
	createFork := capturedCreates[2]
	envFork := toStringSlice(createFork["Env"])
	bindsFork := toStringSlice(createFork["HostConfig"].(map[string]any)["Binds"])
	for _, e := range envFork {
		if strings.HasPrefix(e, "RUNWAY_SHARED_RUSTUP_DIR=") || strings.HasPrefix(e, "PLAYWRIGHT_BROWSERS_PATH=") {
			t.Fatalf("fork PR must not receive shared asset env %q", e)
		}
	}
	for _, b := range bindsFork {
		if strings.Contains(b, "playwright") || strings.Contains(b, filepath.Join(cacheDir, "shared")) {
			t.Fatalf("fork PR must not mount shared asset dir %q", b)
		}
	}
	if !containsString(bindsFork, filepath.Join(cacheDir, "build", scopeB)+":/runway-cache:ro") {
		t.Fatalf("expected fork PR build cache mounted read-only, got %v", bindsFork)
	}

	// 4. InspectCacheUsage counts shared assets.
	usage, err := prov.InspectCacheUsage(context.Background())
	if err != nil {
		t.Fatalf("InspectCacheUsage: %v", err)
	}
	if usage.CacheVolumeCount < 5 {
		t.Fatalf("expected shared assets counted in CacheVolumeCount (>=5), got %d", usage.CacheVolumeCount)
	}

	// 4b. While resB and resFork are active, PruneCache("build_cache") must protect active build cache and shared assets.
	if _, err := prov.PruneCache(context.Background(), "build_cache"); err != nil {
		t.Fatalf("PruneCache(build_cache) while active: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "build", scopeB)); err != nil {
		t.Fatalf("expected active repo B build cache preserved during PruneCache: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "shared", "playwright", "chromium-1148")); err != nil {
		t.Fatalf("expected shared playwright preserved while tool slot active: %v", err)
	}

	// Terminate active jobs before pruning build_cache.
	if err := prov.Terminate(context.Background(), resB.ProviderRef); err != nil {
		t.Fatalf("terminate repo B: %v", err)
	}
	if err := prov.Terminate(context.Background(), resFork.ProviderRef); err != nil {
		t.Fatalf("terminate fork PR: %v", err)
	}

	// 5. PruneCache("build_cache") removes shared assets and rustup sibling .complete marker once jobs terminate.
	report, err := prov.PruneCache(context.Background(), "build_cache")
	if err != nil {
		t.Fatalf("PruneCache(build_cache): %v", err)
	}
	if report.VolumesRemoved < 3 {
		t.Fatalf("expected PruneCache to remove build+shared assets, got %+v", report)
	}
	for _, gone := range []string{
		filepath.Join(cacheDir, "shared", "toolcache", "go", "1.27.5"),
		filepath.Join(cacheDir, "shared", "rustup", "toolchains", "1.100.0-x86_64-unknown-linux-gnu"),
		filepath.Join(cacheDir, "shared", "rustup", "toolchains", "1.100.0-x86_64-unknown-linux-gnu.complete"),
		filepath.Join(cacheDir, "shared", "playwright", "chromium-1148"),
	} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s pruned by build_cache, err=%v", gone, err)
		}
	}
}

func TestDockerProvisionerLiveWorkAndCacheProtectedDuringGCAndPrune(t *testing.T) {
	cacheDir := t.TempDir()
	backdate := func(p string, age time.Duration) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(filepath.Join(p, "data.bin"), make([]byte, 1024*1024), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		ts := time.Now().UTC().Add(-age)
		marker := filepath.Join(p, hostLastUsedMarker)
		_ = os.WriteFile(marker, []byte{}, 0o666)
		_ = os.Chtimes(marker, ts, ts)
		_ = os.Chtimes(p, ts, ts)
	}

	var containersStatus int = http.StatusOK
	var containersResp []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": 4, "MemTotal": int64(8) * 1024 * 1024 * 1024})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid-live-1"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			if containersStatus != http.StatusOK {
				w.WriteHeader(containersStatus)
				_, _ = w.Write([]byte(`{"message":"docker down"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(containersResp)
		case r.Method == http.MethodPost && r.URL.Path == "/containers/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ContainersDeleted": []string{}, "SpaceReclaimed": 0})
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/build/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"SpaceReclaimed": 0})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"VolumesDeleted": []string{}, "SpaceReclaimed": 0})
		case r.Method == http.MethodPost && r.URL.Path == "/images/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ImagesDeleted": []any{}, "SpaceReclaimed": 0})
		default:
			t.Fatalf("unexpected docker request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	// 1. Active provisioned job whose work dir is aged >5m must survive EnforceCacheBudget and PruneCache("all").
	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		MountDockerSocket: true,
		CacheEnabled:      true,
		CacheDir:          cacheDir,
		SandboxRuntime:    "none",
	})
	runnerID := uuid.New()
	shortID := strings.ReplaceAll(runnerID.String(), "-", "")[:12]
	res, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         runnerID,
		RunnerName:       "runway-live-1",
		EncodedJITConfig: "jit-live",
		RepoFullName:     "org/live-repo",
		Pool: domain.RunnerPool{
			Slug:           "runway-ubuntu-4vcpu",
			ContainerImage: "ghcr.io/cubetiqlabs/runway-runner:latest",
			VCPU:           2,
			MemoryMB:       2048,
			CacheEnabled:   true,
			CacheScope:     "repo",
		},
	})
	if err != nil {
		t.Fatalf("Provision failed: %v", err)
	}
	liveWorkDir := filepath.Join(cacheDir, "work", shortID)
	backdate(liveWorkDir, 20*time.Minute)
	if _, err := prov.EnforceCacheBudget(context.Background(), CacheBudgetOptions{MaxBytes: 1, DiskHighWaterPct: 101}); err != nil {
		t.Fatalf("EnforceCacheBudget failed: %v", err)
	}
	if _, err := os.Stat(liveWorkDir); err != nil {
		t.Fatalf("expected active leased work dir preserved during EnforceCacheBudget: %v", err)
	}
	if _, err := prov.PruneCache(context.Background(), "all"); err != nil {
		t.Fatalf("PruneCache(all) failed: %v", err)
	}
	if _, err := os.Stat(liveWorkDir); err != nil {
		t.Fatalf("expected active leased work dir preserved during PruneCache(all): %v", err)
	}
	if err := prov.Terminate(context.Background(), res.ProviderRef); err != nil {
		t.Fatalf("Terminate failed: %v", err)
	}

	// 2. Fresh DockerProvisioner (simulates agent restart with empty in-memory leases):
	// Layer 2 /containers/json mount inspection must protect active and sibling-mounted dirs while removing orphan.
	restartProv := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		MountDockerSocket: true,
		CacheEnabled:      true,
		CacheDir:          cacheDir,
		SandboxRuntime:    "none",
	})
	activeWork := filepath.Join(cacheDir, "work", "active123456")
	siblingWork := filepath.Join(cacheDir, "work", "sibling12345")
	orphanWork := filepath.Join(cacheDir, "work", "orphan123456")
	activeBuild := filepath.Join(cacheDir, "build", "r-active")
	activePW := filepath.Join(cacheDir, "shared", "playwright", "chromium-1200")
	backdate(activeWork, 20*time.Minute)
	backdate(siblingWork, 20*time.Minute)
	backdate(orphanWork, 20*time.Minute)
	backdate(activeBuild, 20*time.Minute)
	backdate(activePW, 20*time.Minute)

	containersResp = []map[string]any{
		{
			"Id":     "runner-active",
			"State":  "running",
			"Labels": map[string]string{"runway.managed": "true", "runway.runner_id": "active123456"},
			"Mounts": []map[string]any{
				{"Source": activeWork},
				{"Source": activeBuild},
				{"Source": filepath.Join(cacheDir, "shared", "playwright")},
			},
		},
		{
			"Id":     "sibling-trivy",
			"State":  "running",
			"Labels": map[string]string{},
			"Mounts": []map[string]any{
				{"Source": filepath.Join(siblingWork, "repo", "sub")},
			},
		},
	}

	if _, err := restartProv.EnforceCacheBudget(context.Background(), CacheBudgetOptions{MaxBytes: 1, DiskHighWaterPct: 101}); err != nil {
		t.Fatalf("restart EnforceCacheBudget failed: %v", err)
	}
	for _, keep := range []string{activeWork, siblingWork, activeBuild, activePW} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected live-mounted dir %s preserved after restart GC: %v", keep, err)
		}
	}
	if _, err := os.Stat(orphanWork); !os.IsNotExist(err) {
		t.Fatalf("expected truly orphaned work dir %s evicted, err=%v", orphanWork, err)
	}

	// 3. Fail-safe: when /containers/json returns 500, host-backed dirs must NOT be deleted.
	failWork := filepath.Join(cacheDir, "work", "failsafe1234")
	failBuild := filepath.Join(cacheDir, "build", "r-failsafe")
	backdate(failWork, 20*time.Minute)
	backdate(failBuild, 20*time.Minute)
	containersStatus = http.StatusInternalServerError

	if _, err := restartProv.EnforceCacheBudget(context.Background(), CacheBudgetOptions{MaxBytes: 1, DiskHighWaterPct: 101}); err != nil {
		t.Fatalf("fail-safe EnforceCacheBudget failed: %v", err)
	}
	if _, err := restartProv.PruneCache(context.Background(), "all"); err != nil {
		t.Fatalf("fail-safe PruneCache(all) failed: %v", err)
	}
	for _, keep := range []string{failWork, failBuild} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected host dir %s preserved when Docker API fails: %v", keep, err)
		}
	}
}

func TestDockerProvisionerSlottedGoCacheAndMirror(t *testing.T) {
	cacheDir := t.TempDir()
	var capturedCreates []map[string]any

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": 4, "MemTotal": int64(8) * 1024 * 1024 * 1024})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			capturedCreates = append(capturedCreates, body)
			w.WriteHeader(http.StatusCreated)
			id := "cid-slot-" + string(rune('0'+len(capturedCreates)-1))
			_, _ = w.Write([]byte(`{"Id":"` + id + `"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ContainersDeleted": []string{}, "SpaceReclaimed": 0})
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}, "Images": []any{}, "BuildCache": []any{}, "Containers": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/images/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"ImagesDeleted": []any{}, "SpaceReclaimed": 0})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"VolumesDeleted": []string{}, "SpaceReclaimed": 0})
		case r.Method == http.MethodPost && r.URL.Path == "/build/prune":
			_ = json.NewEncoder(w).Encode(map[string]any{"SpaceReclaimed": 0})
		default:
			t.Fatalf("unexpected docker request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer ts.Close()

	prov := NewDockerProvisionerWithOptions(ts.URL, DockerOptions{
		MountDockerSocket: true,
		CacheEnabled:      true,
		CacheDir:          cacheDir,
		SandboxRuntime:    "none",
	})

	pool := domain.RunnerPool{
		Slug:           "runway-ubuntu-4vcpu",
		ContainerImage: "ghcr.io/cubetiqlabs/runway-runner:latest",
		VCPU:           2,
		MemoryMB:       2048,
		CacheEnabled:   true,
		CacheScope:     "repo",
	}

	// Provision two concurrent jobs for the same repo.
	res0, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runway-slot-0",
		EncodedJITConfig: "jit-0",
		RepoFullName:     "org/same-repo",
		Pool:             pool,
	})
	if err != nil {
		t.Fatalf("provision slot 0: %v", err)
	}
	res1, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runway-slot-1",
		EncodedJITConfig: "jit-1",
		RepoFullName:     "org/same-repo",
		Pool:             pool,
	})
	if err != nil {
		t.Fatalf("provision slot 1: %v", err)
	}

	env0 := toStringSlice(capturedCreates[0]["Env"])
	env1 := toStringSlice(capturedCreates[1]["Env"])
	binds0 := toStringSlice(capturedCreates[0]["HostConfig"].(map[string]any)["Binds"])
	for _, want := range []string{
		"GOMODCACHE=/runway-cache/gomod/slot-0",
		"GOCACHE=/runway-cache/gocache/slot-0",
		"NPM_CONFIG_CACHE=/runway-cache/npm/slot-0",
		"PIP_CACHE_DIR=/runway-cache/pip/slot-0",
		"ZSTD_NBTHREADS=2",
		"GOPROXY=file:///runway-gomod-mirror|https://proxy.golang.org,direct",
	} {
		if !containsString(env0, want) {
			t.Fatalf("expected slot 0 env %q, got %v", want, env0)
		}
	}
	for _, want := range []string{
		"GOMODCACHE=/runway-cache/gomod/slot-1",
		"GOCACHE=/runway-cache/gocache/slot-1",
		"NPM_CONFIG_CACHE=/runway-cache/npm/slot-1",
		"PIP_CACHE_DIR=/runway-cache/pip/slot-1",
		"ZSTD_NBTHREADS=2",
	} {
		if !containsString(env1, want) {
			t.Fatalf("expected slot 1 env %q, got %v", want, env1)
		}
	}
	if !containsString(binds0, filepath.Join(cacheDir, "shared", "gomod-mirror")+":/runway-gomod-mirror:ro") {
		t.Fatalf("expected /runway-gomod-mirror:ro bind for slot 0, got %v", binds0)
	}
	// Verify defaultRunnerCmd syntax with GOPROXY and ZSTD_NBTHREADS persistence.
	cmd0 := toStringSlice(capturedCreates[0]["Cmd"])
	if len(cmd0) != 1 || !strings.Contains(cmd0[0], "GOPROXY") || !strings.Contains(cmd0[0], "ZSTD_NBTHREADS") {
		t.Fatalf("expected GOPROXY and ZSTD_NBTHREADS in defaultRunnerCmd")
	}
	if out, err := exec.Command("sh", "-n", "-c", cmd0[0]).CombinedOutput(); err != nil {
		t.Fatalf("defaultRunnerCmd failed POSIX sh -n syntax check: %v (%s)", err, string(out))
	}

	// Fork PR must not receive /runway-gomod-mirror or GOPROXY.
	resFork, err := prov.Provision(context.Background(), ProvisionRequest{
		RunnerID:         uuid.New(),
		RunnerName:       "runway-slot-fork",
		EncodedJITConfig: "jit-fork",
		RepoFullName:     "org/same-repo",
		IsForkPR:         true,
		Pool:             pool,
	})
	if err != nil {
		t.Fatalf("provision fork: %v", err)
	}
	envFork := toStringSlice(capturedCreates[2]["Env"])
	bindsFork := toStringSlice(capturedCreates[2]["HostConfig"].(map[string]any)["Binds"])
	for _, e := range envFork {
		if strings.HasPrefix(e, "GOPROXY=") {
			t.Fatalf("fork PR must not receive GOPROXY mirror env %q", e)
		}
	}
	for _, b := range bindsFork {
		if strings.Contains(b, "gomod-mirror") {
			t.Fatalf("fork PR must not mount gomod-mirror %q", b)
		}
	}

	// Simulate slot 0 downloading a module zip/mod/info, a 0444 unpacked file, and a stale gocache file.
	scope := prov.cache.ScopeKey(pool.Slug, "org/same-repo", "repo")
	slotModDir := filepath.Join(cacheDir, "build", scope, "gomod", "slot-0")
	dlDir := filepath.Join(slotModDir, "cache", "download", "github.com", "example", "mod", "@v")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatalf("mkdir dlDir: %v", err)
	}
	zipSrc := filepath.Join(dlDir, "v1.0.0.zip")
	if err := os.WriteFile(zipSrc, []byte("zip-bytes"), 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dlDir, "v1.0.0.mod"), []byte("module github.com/example/mod"), 0o644); err != nil {
		t.Fatalf("write mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dlDir, "v1.0.0.info"), []byte(`{"Version":"v1.0.0"}`), 0o644); err != nil {
		t.Fatalf("write info: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dlDir, "list"), []byte("v1.0.0\n"), 0o644); err != nil {
		t.Fatalf("write list: %v", err)
	}
	roSrc := filepath.Join(slotModDir, "github.com", "example", "mod@v1.0.0", "file.go")
	if err := os.MkdirAll(filepath.Dir(roSrc), 0o755); err != nil {
		t.Fatalf("mkdir roSrc: %v", err)
	}
	if err := os.WriteFile(roSrc, []byte("package mod"), 0o444); err != nil {
		t.Fatalf("write roSrc: %v", err)
	}
	staleGoCache := filepath.Join(cacheDir, "build", scope, "gocache", "slot-0", "ab", "stale")
	if err := os.MkdirAll(filepath.Dir(staleGoCache), 0o755); err != nil {
		t.Fatalf("mkdir staleGoCache: %v", err)
	}
	if err := os.WriteFile(staleGoCache, []byte("old"), 0o644); err != nil {
		t.Fatalf("write staleGoCache: %v", err)
	}
	oldTS := time.Now().Add(-72 * time.Hour)
	_ = os.Chtimes(staleGoCache, oldTS, oldTS)

	// Terminate all jobs.
	if err := prov.Terminate(context.Background(), res0.ProviderRef); err != nil {
		t.Fatalf("terminate slot 0: %v", err)
	}
	if err := prov.Terminate(context.Background(), res1.ProviderRef); err != nil {
		t.Fatalf("terminate slot 1: %v", err)
	}
	if err := prov.Terminate(context.Background(), resFork.ProviderRef); err != nil {
		t.Fatalf("terminate fork: %v", err)
	}

	// Verify zero-copy promotion, @v/list skipped, writable 0444 file, and stale gocache trimmed.
	mirrorZip := filepath.Join(cacheDir, "shared", "gomod-mirror", "github.com", "example", "mod", "@v", "v1.0.0.zip")
	srcInfo, err := os.Stat(zipSrc)
	if err != nil {
		t.Fatalf("stat zipSrc: %v", err)
	}
	dstInfo, err := os.Stat(mirrorZip)
	if err != nil {
		t.Fatalf("stat mirrorZip: %v", err)
	}
	if !os.SameFile(srcInfo, dstInfo) {
		t.Fatalf("expected zero-copy hardlink in shared/gomod-mirror")
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "shared", "gomod-mirror", "github.com", "example", "mod", "@v", "list")); !os.IsNotExist(err) {
		t.Fatalf("expected @v/list skipped in shared/gomod-mirror")
	}
	roInfo, err := os.Stat(roSrc)
	if err != nil {
		t.Fatalf("stat roSrc: %v", err)
	}
	if roInfo.Mode().Perm()&0o600 != 0o600 {
		t.Fatalf("expected roSrc made user-writable, got %o", roInfo.Mode().Perm())
	}
	if _, err := os.Stat(staleGoCache); !os.IsNotExist(err) {
		t.Fatalf("expected stale gocache file trimmed on Terminate, err=%v", err)
	}

	// Verify PruneCache("build_cache") removes shared/gomod-mirror/* once jobs terminate.
	if _, err := prov.PruneCache(context.Background(), "build_cache"); err != nil {
		t.Fatalf("PruneCache(build_cache): %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "shared", "gomod-mirror", "github.com")); !os.IsNotExist(err) {
		t.Fatalf("expected shared/gomod-mirror/github.com pruned by build_cache, err=%v", err)
	}
}

func toStringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
