package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type fakeSecret struct {
	id     string
	name   string
	labels map[string]string
}

type createRequest struct {
	Name   string            `json:"Name"`
	Data   string            `json:"Data"`
	Labels map[string]string `json:"Labels"`
}

type engineReply struct {
	status int
	body   string
}

type fakeEngine struct {
	mu             sync.Mutex
	nodeState      string
	control        bool
	ignoreFilters  bool
	secrets        []fakeSecret
	nextID         int
	creates        []createRequest
	createReplies  map[string]engineReply
	removeReplies  map[string]engineReply
	removeAttempts []string
	removed        []string
	listFilters    []string
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		nodeState:     "active",
		control:       true,
		createReplies: make(map[string]engineReply),
		removeReplies: make(map[string]engineReply),
	}
}

func (e *fakeEngine) add(name string, labels map[string]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nextID++
	e.secrets = append(e.secrets, fakeSecret{id: fmt.Sprintf("id%d", e.nextID), name: name, labels: labels})
}

type engineLog struct {
	creates        []createRequest
	removeAttempts []string
	removed        []string
	listFilters    []string
	secretCount    int
}

func (e *fakeEngine) log() engineLog {
	e.mu.Lock()
	defer e.mu.Unlock()
	return engineLog{
		creates:        slices.Clone(e.creates),
		removeAttempts: slices.Clone(e.removeAttempts),
		removed:        slices.Clone(e.removed),
		listFilters:    slices.Clone(e.listFilters),
		secretCount:    len(e.secrets),
	}
}

func (e *fakeEngine) configure(change func(*fakeEngine)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change(e)
}

func managedLabels(stack string) map[string]string {
	return map[string]string{labelManagedBy: managedByValue, labelStack: stack}
}

func writeReply(w http.ResponseWriter, reply engineReply) {
	w.WriteHeader(reply.status)
	_, _ = w.Write([]byte(reply.body))
}

func (e *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/info":
		_ = json.NewEncoder(w).Encode(map[string]any{"Swarm": map[string]any{"LocalNodeState": e.nodeState, "ControlAvailable": e.control}})
	case r.Method == http.MethodGet && r.URL.Path == "/secrets":
		raw := r.URL.Query().Get("filters")
		e.listFilters = append(e.listFilters, raw)
		var filters map[string][]string
		_ = json.Unmarshal([]byte(raw), &filters)
		var list []map[string]any
		for _, secret := range e.secrets {
			matches := true
			for _, label := range filters["label"] {
				key, value, _ := strings.Cut(label, "=")
				if secret.labels[key] != value {
					matches = false
				}
			}
			if matches || e.ignoreFilters {
				list = append(list, map[string]any{"ID": secret.id, "Spec": map[string]any{"Name": secret.name, "Labels": secret.labels}})
			}
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodPost && r.URL.Path == "/secrets/create":
		var request createRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		e.creates = append(e.creates, request)
		if reply, forced := e.createReplies[request.Name]; forced {
			writeReply(w, reply)
			return
		}
		for _, secret := range e.secrets {
			if secret.name == request.Name {
				writeReply(w, engineReply{http.StatusConflict, `{"message":"rpc error: code = AlreadyExists desc = secret ` + request.Name + ` already exists"}`})
				return
			}
		}
		e.nextID++
		id := fmt.Sprintf("id%d", e.nextID)
		e.secrets = append(e.secrets, fakeSecret{id: id, name: request.Name, labels: request.Labels})
		writeReply(w, engineReply{http.StatusCreated, `{"ID":"` + id + `"}`})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/secrets/"):
		id := strings.TrimPrefix(r.URL.Path, "/secrets/")
		index := slices.IndexFunc(e.secrets, func(secret fakeSecret) bool { return secret.id == id })
		if index < 0 {
			writeReply(w, engineReply{http.StatusNotFound, `{"message":"secret ` + id + ` not found"}`})
			return
		}
		name := e.secrets[index].name
		e.removeAttempts = append(e.removeAttempts, name)
		if reply, forced := e.removeReplies[name]; forced {
			writeReply(w, reply)
			return
		}
		e.secrets = slices.Delete(e.secrets, index, index+1)
		e.removed = append(e.removed, name)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func startFakeEngine(t *testing.T, engine *fakeEngine) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bxe")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: engine}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = os.RemoveAll(dir)
	})
	return "unix://" + socket
}

const (
	dbValue  = "kv-sentinel-db-value"
	apiValue = "kv-sentinel-api-value"
)

type swarmFixture struct {
	engine *fakeEngine
	dir    string
	env    []string
}

func newSwarmFixture(t *testing.T) swarmFixture {
	t.Helper()
	engine := newFakeEngine()
	kv := fakeKV(t, map[string]any{
		"/v1/kv/data/t/a/runtime": map[string]any{"DB_PASSWORD": dbValue, "API_TOKEN": apiValue},
		"/v1/kv/data/t/a/empty":   map[string]any{"BLANK": ""},
	})
	return swarmFixture{
		engine: engine,
		dir:    t.TempDir(),
		env:    []string{"DOCKER_HOST=" + startFakeEngine(t, engine), "BAO_ADDR=" + kv.URL, "BAO_TOKEN=test-token"},
	}
}

func (f swarmFixture) run(t *testing.T, extraEnv []string, args ...string) processResult {
	t.Helper()
	return runBaoExec(t, f.dir, append(slices.Clone(f.env), extraEnv...), append([]string{"swarm-sync"}, args...)...)
}

func expectedSHA8(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:8]
}

func TestSecretNameDefaultAndFolded(t *testing.T) {
	name, sha8 := secretName("demo", "DB_PASSWORD", "v")
	if sha8 != expectedSHA8("v") || name != "demo_db_password_"+expectedSHA8("v") {
		t.Fatalf("default name = %q (%s)", name, sha8)
	}

	exact, _ := secretName("s", strings.Repeat("K", 53), "v")
	if len(exact) != 64 || exact != "s_"+strings.Repeat("k", 53)+"_"+expectedSHA8("v") {
		t.Fatalf("a 64-character name must stay unfolded: %q (%d)", exact, len(exact))
	}

	stack := "a-very-long-stack-name-for-testing"
	key := "AN_EXTREMELY_LONG_FIELD_NAME_FOR_FOLDING"
	folded, _ := secretName(stack, key, "v")
	keySum := sha256.Sum256([]byte(stack + ":" + key))
	want := "a-very-long-stac_" + hex.EncodeToString(keySum[:])[:4] + "_an_extremely_long_field__" + expectedSHA8("v")
	if folded != want {
		t.Fatalf("folded = %q, want %q", folded, want)
	}
	if len(folded) > 64 {
		t.Fatalf("folded name is %d characters", len(folded))
	}
	again, _ := secretName(stack, key, "v")
	if again != folded {
		t.Fatalf("folding is not deterministic: %q vs %q", again, folded)
	}
	otherStack, _ := secretName("a-very-long-stack-name-for-other", key, "v")
	otherKey, _ := secretName(stack, "AN_EXTREMELY_LONG_FIELD_NAME_FOR_OTHERS", "v")
	if otherStack == folded || otherKey == folded || otherStack == otherKey {
		t.Fatalf("folded names collide: %q %q %q", folded, otherStack, otherKey)
	}
	if len(otherStack) > 64 || len(otherKey) > 64 {
		t.Fatalf("folded names too long: %q %q", otherStack, otherKey)
	}
}

func TestParseSwarmSyncArgs(t *testing.T) {
	opts, help, err := parseSwarmSyncArgs([]string{"--stack", "demo", "--path=kv/t/a/runtime", "--path", "kv/t/a/ci", "--keys", "A,B", "--keys=B,C", "--env-file", "deploy.env", "--prune", "false", "--", "docker", "stack", "deploy"})
	if err != nil || help {
		t.Fatalf("help=%v err=%v", help, err)
	}
	if opts.stack != "demo" || len(opts.paths) != 2 || strings.Join(opts.keys, ",") != "A,B,C" || opts.prune {
		t.Fatalf("opts = %+v", opts)
	}
	if opts.envFile != (envFileSource{path: "deploy.env", required: true}) {
		t.Fatalf("envFile = %+v", opts.envFile)
	}
	if strings.Join(opts.command, " ") != "docker stack deploy" {
		t.Fatalf("command = %v", opts.command)
	}

	defaults, _, err := parseSwarmSyncArgs([]string{"--stack=demo", "--path", "kv/t/a/runtime", "--prune=true", "--", "true"})
	if err != nil || !defaults.prune || defaults.envFile != (envFileSource{path: ".env"}) || defaults.keys != nil {
		t.Fatalf("defaults = %+v err=%v", defaults, err)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--path", "kv/t/a/runtime", "--", "true"}, "usage: --stack is required"},
		{[]string{"--stack", "-bad", "--path", "kv/t/a/runtime", "--", "true"}, `usage: invalid --stack "-bad"`},
		{[]string{"--stack", "a b", "--path", "kv/t/a/runtime", "--", "true"}, `usage: invalid --stack "a b"`},
		{[]string{"--stack", "demo", "--", "true"}, "usage: at least one --path is required"},
		{[]string{"--stack", "demo", "--path", "kv/t/a/runtime"}, "usage: no command after --"},
		{[]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--prune", "yes", "--", "true"}, "usage: --prune must be true or false"},
		{[]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--keys", "A,", "--", "true"}, "usage: --keys has an empty entry"},
		{[]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--keys", "1A", "--", "true"}, `usage: invalid --keys entry "1A"`},
		{[]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--bogus", "--", "true"}, `usage: unexpected argument "--bogus"`},
		{[]string{"--stack"}, "usage: --stack needs a value"},
	} {
		_, _, err := parseSwarmSyncArgs(tc.args)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Fatalf("%v: error = %v, want prefix %q", tc.args, err, tc.want)
		}
	}
}

func TestSwarmSyncRequiresActiveManager(t *testing.T) {
	for _, tc := range []struct {
		state   string
		control bool
	}{{"inactive", false}, {"active", false}, {"pending", true}} {
		f := newSwarmFixture(t)
		f.engine.configure(func(e *fakeEngine) {
			e.nodeState = tc.state
			e.control = tc.control
		})
		result := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
		want := fmt.Sprintf("bao-exec: docker: this Docker Engine is not an active Swarm manager (LocalNodeState=%q, ControlAvailable=%t)\n", tc.state, tc.control)
		if result.code != 1 || result.stderr != want {
			t.Fatalf("%s/%t: exit %d, stderr %q", tc.state, tc.control, result.code, result.stderr)
		}
		if result.stdout != "" || len(f.engine.log().creates) != 0 {
			t.Fatalf("%s/%t: command ran or secrets were created", tc.state, tc.control)
		}
	}
}

func TestSwarmSyncDockerHostMustBeUnix(t *testing.T) {
	f := newSwarmFixture(t)
	for _, host := range []string{"tcp://127.0.0.1:2375", "ssh://user@host", "unix://"} {
		result := f.run(t, []string{"DOCKER_HOST=" + host}, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
		if result.code != 1 || result.stderr != "bao-exec: config: DOCKER_HOST must be a unix://<socket path> address\n" || result.stdout != "" {
			t.Fatalf("%s: exit %d, stderr %q", host, result.code, result.stderr)
		}
	}
	unreachable := f.run(t, []string{"DOCKER_HOST=unix:///tmp/bao-exec-no-such.sock"}, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
	if unreachable.code != 1 || unreachable.stderr != "bao-exec: docker: cannot reach the Docker Engine at /tmp/bao-exec-no-such.sock\n" {
		t.Fatalf("unreachable socket: exit %d, stderr %q", unreachable.code, unreachable.stderr)
	}
}

func TestSwarmSyncCreatesSecretsAndExportsOnlyNames(t *testing.T) {
	f := newSwarmFixture(t)
	envFile := strings.Join([]string{
		"# deploy settings",
		"",
		"LOG_LEVEL=debug",
		"export REGION='eu west'",
		`DSN="host=db port=5432"`,
		"CALLER_SET=from-file",
		"BAO_SEC_DB_PASSWORD=from-file",
	}, "\n")
	writeFixtureFile(t, f.dir, ".env", envFile)
	tmp := t.TempDir()
	result := f.run(t, []string{"CALLER_SET=from-caller", "TMPDIR=" + tmp}, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 0 {
		t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
	}
	dbName := "demo_db_password_" + expectedSHA8(dbValue)
	apiName := "demo_api_token_" + expectedSHA8(apiValue)

	if len(f.engine.log().creates) != 2 {
		t.Fatalf("creates = %+v", f.engine.log().creates)
	}
	values := map[string]string{"DB_PASSWORD": dbValue, "API_TOKEN": apiValue}
	names := map[string]string{"DB_PASSWORD": dbName, "API_TOKEN": apiName}
	for _, request := range f.engine.log().creates {
		key := request.Labels[labelKey]
		if request.Name != names[key] {
			t.Fatalf("secret for %s named %q, want %q", key, request.Name, names[key])
		}
		data, err := base64.StdEncoding.DecodeString(request.Data)
		if err != nil || string(data) != values[key] {
			t.Fatalf("secret %s data does not decode to the KV value", request.Name)
		}
		wantLabels := map[string]string{labelManagedBy: "bao-exec", labelStack: "demo", labelKey: key, labelSHA8: expectedSHA8(values[key])}
		if fmt.Sprint(request.Labels) != fmt.Sprint(wantLabels) {
			t.Fatalf("labels = %v, want %v", request.Labels, wantLabels)
		}
	}
	if len(f.engine.log().listFilters) != 1 || f.engine.log().listFilters[0] != `{"label":["managed-by=bao-exec","bao-exec.stack=demo"]}` {
		t.Fatalf("list filters = %v", f.engine.log().listFilters)
	}

	dump := parseEnvDump(t, result.stdout)
	want := map[string]string{
		"BAO_SEC_DB_PASSWORD": dbName,
		"BAO_SEC_API_TOKEN":   apiName,
		"LOG_LEVEL":           "debug",
		"REGION":              "eu west",
		"DSN":                 "host=db port=5432",
		"CALLER_SET":          "from-caller",
	}
	for name, value := range want {
		if dump.Env[name] != value {
			t.Fatalf("%s = %q, want %q", name, dump.Env[name], value)
		}
	}
	for name, value := range dump.Env {
		assertNoLeak(t, name+"="+value, dbValue, apiValue)
	}
	assertNoLeak(t, result.stderr, dbValue, apiValue)
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("swarm-sync left files in TMPDIR: %v %v", entries, err)
	}
}

func TestSwarmSyncWithoutEnvFile(t *testing.T) {
	f := newSwarmFixture(t)
	result := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 0 {
		t.Fatalf("absent default .env: exit %d, stderr %q", result.code, result.stderr)
	}
	result = f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--env-file", "missing.env", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 1 || !strings.HasPrefix(result.stderr, `bao-exec: config: cannot read env file "missing.env"`) || result.stdout != "" {
		t.Fatalf("absent explicit env file: exit %d, stderr %q", result.code, result.stderr)
	}
	writeFixtureFile(t, f.dir, ".env", "GOOD=1\nbroken line with leak-sentinel\n")
	result = f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 1 || result.stderr != "bao-exec: config: .env line 2: not a KEY=VALUE assignment\n" || result.stdout != "" {
		t.Fatalf("invalid .env: exit %d, stderr %q", result.code, result.stderr)
	}
}

func TestSwarmSyncIsIdempotent(t *testing.T) {
	f := newSwarmFixture(t)
	args := append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)
	first := f.run(t, nil, args...)
	second := f.run(t, nil, args...)
	if first.code != 0 || second.code != 0 {
		t.Fatalf("exits %d/%d, stderr %q / %q", first.code, second.code, first.stderr, second.stderr)
	}
	if len(f.engine.log().creates) != 2 || f.engine.log().secretCount != 2 {
		t.Fatalf("second run created again: creates=%d secrets=%d", len(f.engine.log().creates), f.engine.log().secretCount)
	}
	if parseEnvDump(t, second.stdout).Env["BAO_SEC_DB_PASSWORD"] != "demo_db_password_"+expectedSHA8(dbValue) {
		t.Fatalf("second run did not export the existing name")
	}

	raced := newSwarmFixture(t)
	dbName := "demo_db_password_" + expectedSHA8(dbValue)
	raced.engine.configure(func(e *fakeEngine) {
		e.createReplies[dbName] = engineReply{http.StatusConflict, `{"message":"rpc error: code = AlreadyExists desc = secret ` + dbName + ` already exists"}`}
	})
	result := raced.run(t, nil, args...)
	if result.code != 0 || parseEnvDump(t, result.stdout).Env["BAO_SEC_DB_PASSWORD"] != dbName {
		t.Fatalf("409 on create must count as created: exit %d, stderr %q", result.code, result.stderr)
	}
}

func TestSwarmSyncKeysSelectFields(t *testing.T) {
	f := newSwarmFixture(t)
	result := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--keys", "DB_PASSWORD", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 0 {
		t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
	}
	dump := parseEnvDump(t, result.stdout)
	if _, found := dump.Env["BAO_SEC_API_TOKEN"]; found || dump.Env["BAO_SEC_DB_PASSWORD"] == "" {
		t.Fatalf("--keys did not filter: %v", dump.Env)
	}
	if len(f.engine.log().creates) != 1 || f.engine.log().creates[0].Labels[labelKey] != "DB_PASSWORD" {
		t.Fatalf("creates = %+v", f.engine.log().creates)
	}

	repeated := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--keys", "DB_PASSWORD", "--keys", "API_TOKEN", "--prune=false", "--"}, dumpEnvCommand(t, 0)...)...)
	if repeated.code != 0 || parseEnvDump(t, repeated.stdout).Env["BAO_SEC_API_TOKEN"] == "" {
		t.Fatalf("repeated --keys: exit %d, stderr %q", repeated.code, repeated.stderr)
	}

	missing := newSwarmFixture(t)
	result = missing.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--keys", "DB_PASSWORD,MISSING", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 1 || result.stderr != "bao-exec: field: --keys \"MISSING\" is not a field of the given paths\n" {
		t.Fatalf("missing key: exit %d, stderr %q", result.code, result.stderr)
	}
	if result.stdout != "" || len(missing.engine.log().creates) != 0 {
		t.Fatalf("missing key still created secrets or ran the command")
	}
}

func TestSwarmSyncRejectsEmptyValue(t *testing.T) {
	f := newSwarmFixture(t)
	result := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/empty", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 1 || result.stderr != "bao-exec: field: \"BLANK\" is empty; a Swarm secret cannot be empty\n" || len(f.engine.log().creates) != 0 {
		t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
	}
}

func TestSwarmSyncCreateFailureLeaksNothing(t *testing.T) {
	f := newSwarmFixture(t)
	dbName := "demo_db_password_" + expectedSHA8(dbValue)
	f.engine.configure(func(e *fakeEngine) {
		e.createReplies[dbName] = engineReply{http.StatusBadRequest, `{"message":"invalid secret spec"}`}
	})
	result := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
	want := "bao-exec: docker: creating secret " + dbName + ": HTTP 400: invalid secret spec\n"
	if result.code != 1 || result.stderr != want || result.stdout != "" {
		t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
	}
	assertNoLeak(t, result.stderr, dbValue, apiValue, base64.StdEncoding.EncodeToString([]byte(dbValue)))
}

func TestSwarmSyncPassesThroughExitCodeWithoutPruning(t *testing.T) {
	f := newSwarmFixture(t)
	f.engine.add("demo_db_password_00000000", managedLabels("demo"))
	result := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 7)...)...)
	if result.code != 7 || result.stderr != "" {
		t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
	}
	signaled := f.run(t, nil, "--stack", "demo", "--path", "kv/t/a/runtime", "--", testBinary(t), "kill-self")
	if signaled.code != 128+int(syscall.SIGTERM) || signaled.stderr != "" {
		t.Fatalf("signaled child: exit %d, stderr %q", signaled.code, signaled.stderr)
	}
	if len(f.engine.log().removeAttempts) != 0 {
		t.Fatalf("pruned after a failed command: %v", f.engine.log().removeAttempts)
	}
}

func TestSwarmSyncForwardsTerminationSignal(t *testing.T) {
	f := newSwarmFixture(t)
	cmd := baoExecCommand(t, f.dir, f.env, "swarm-sync", "--stack", "demo", "--path", "kv/t/a/runtime", "--", testBinary(t), "wait-for-signal")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("child not ready: %q %v", line, err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("SIGTERM was not forwarded to the child")
	}
	if code := cmd.ProcessState.ExitCode(); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("exit = %d", code)
	}
	if len(f.engine.log().removeAttempts) != 0 {
		t.Fatalf("pruned after a signaled command: %v", f.engine.log().removeAttempts)
	}
}

func TestSwarmSyncPrunesOnlyStaleManagedSecrets(t *testing.T) {
	f := newSwarmFixture(t)
	activeDB := "demo_db_password_" + expectedSHA8(dbValue)
	f.engine.add(activeDB, managedLabels("demo"))
	f.engine.add("demo_db_password_00000000", managedLabels("demo"))
	f.engine.add("demo_api_token_00000000", managedLabels("demo"))
	f.engine.add("demo_rolled_back_00000000", managedLabels("demo"))
	f.engine.add("demo_vanished_00000000", managedLabels("demo"))
	f.engine.add("other_db_password_11111111", managedLabels("other"))
	f.engine.add("demo_manual_22222222", map[string]string{labelStack: "demo"})
	f.engine.add("demo_foreign_33333333", map[string]string{labelManagedBy: "someone-else", labelStack: "demo"})
	f.engine.configure(func(e *fakeEngine) {
		e.ignoreFilters = true
		e.removeReplies["demo_api_token_00000000"] = engineReply{http.StatusBadRequest, `{"message":"rpc error: code = InvalidArgument desc = secret 'demo_api_token_00000000' is in use by the following service: demo_app"}`}
		e.removeReplies["demo_rolled_back_00000000"] = engineReply{http.StatusConflict, `{"message":"conflict"}`}
		e.removeReplies["demo_vanished_00000000"] = engineReply{http.StatusNotFound, `{"message":"secret not found"}`}
	})

	result := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 0 || result.stderr != "" {
		t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
	}
	attempts := slices.Sorted(slices.Values(f.engine.log().removeAttempts))
	wantAttempts := []string{"demo_api_token_00000000", "demo_db_password_00000000", "demo_rolled_back_00000000", "demo_vanished_00000000"}
	if !slices.Equal(attempts, wantAttempts) {
		t.Fatalf("remove attempts = %v, want %v", attempts, wantAttempts)
	}
	if !slices.Equal(f.engine.log().removed, []string{"demo_db_password_00000000"}) {
		t.Fatalf("removed = %v", f.engine.log().removed)
	}
}

func TestSwarmSyncPruneReportsOtherFailures(t *testing.T) {
	f := newSwarmFixture(t)
	f.engine.add("demo_db_password_00000000", managedLabels("demo"))
	f.engine.configure(func(e *fakeEngine) {
		e.removeReplies["demo_db_password_00000000"] = engineReply{http.StatusInternalServerError, `{"message":"raft unavailable"}`}
	})
	result := f.run(t, nil, append([]string{"--stack", "demo", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 1 || !strings.HasSuffix(result.stderr, "bao-exec: docker: removing secret demo_db_password_00000000: HTTP 500: raft unavailable\n") {
		t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
	}
	assertNoLeak(t, result.stderr, dbValue, apiValue)
}

func TestSwarmSyncPruneFalseKeepsOldSecrets(t *testing.T) {
	for _, flag := range [][]string{{"--prune=false"}, {"--prune", "false"}} {
		f := newSwarmFixture(t)
		f.engine.add("demo_db_password_00000000", managedLabels("demo"))
		args := append(append([]string{"--stack", "demo", "--path", "kv/t/a/runtime"}, flag...), "--")
		result := f.run(t, nil, append(args, dumpEnvCommand(t, 0)...)...)
		if result.code != 0 || len(f.engine.log().removeAttempts) != 0 {
			t.Fatalf("%v: exit %d, attempts %v", flag, result.code, f.engine.log().removeAttempts)
		}
	}
}
