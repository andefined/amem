package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeOllama embeds text as a hashed bag of words, so shared words mean similarity.
func fakeOllama(t testing.TB, down *atomic.Bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "model not loaded", http.StatusServiceUnavailable)
			return
		}
		var in struct{ Input string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		v := make([]float32, 256)
		for _, tok := range Tokens(in.Input) {
			h := fnv.New32a()
			_, _ = h.Write([]byte(tok))
			v[h.Sum32()%256]++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{v}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// newStore needs a disposable Redis 8: it flushes the selected database.
func newStore(t testing.TB) (*Store, *atomic.Bool) {
	t.Helper()
	url := os.Getenv("AMEM_TEST_REDIS")
	if url == "" {
		t.Skip("set AMEM_TEST_REDIS to a DISPOSABLE database, e.g. redis://127.0.0.1:6399/9")
	}
	r, err := NewRedis(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if _, err := r.Do(context.Background(), "FLUSHDB"); err != nil {
		t.Fatal(err)
	}
	down := new(atomic.Bool)
	return &Store{R: r, E: NewEmbedder(fakeOllama(t, down), "fake")}, down
}

func mustAdd(t testing.TB, s *Store, project, kind, text string, supersedes ...string) AddResult {
	t.Helper()
	res, err := s.Add(context.Background(), Memory{Project: project, Kind: kind, Text: text}, supersedes)
	if err != nil {
		t.Fatalf("Add(%q): %v", text, err)
	}
	return res
}

func recallIDs(t *testing.T, s *Store, project, query, kind string) []string {
	t.Helper()
	ms, _, err := s.Recall(context.Background(), project, query, kind, 10)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range ms {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestTokens(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"ERR-4012", []string{"err-4012", "err", "4012"}},
		{"parseOrderBook()", []string{"parseorderbook", "parse", "order", "book"}},
		{"internal/feed/hub.go.", []string{"internal/feed/hub.go", "internal", "feed", "hub", "go"}},
		{"Η απόφαση της ομάδας", []string{"αποφαση", "τησ", "ομαδασ"}},
		{"  a - ", nil},
	} {
		if got := Tokens(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("Tokens(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNextVersion(t *testing.T) {
	for _, tc := range []struct{ last, labels, want string }{
		{"", "", ""},
		{"", "bug\n", "v0.1.0"},
		{"v0.1.0", "\n", "v0.1.1"}, // one pull request without labels
		{"v0.1.9", "bug\nrelease:minor,docs\n\n", "v0.2.0"},
		{"v1.2.3", "release:major\nrelease:minor\n", "v2.0.0"},
		{"v1.2.3", "release:skip\n", ""},
		{"v1.2.3", "release:skip\ndocs\n", "v1.2.4"},
	} {
		cmd := exec.Command("./scripts/next-version.sh", tc.last) //nolint:gosec,noctx // fixed script, test inputs
		cmd.Stdin = strings.NewReader(tc.labels)
		out, err := cmd.Output()
		if got := strings.TrimSpace(string(out)); err != nil || got != tc.want {
			t.Errorf("after %q with %q: %q %v, want %q", tc.last, tc.labels, got, err, tc.want)
		}
	}
}

// The README must mention every command and setting that the usage text lists.
func TestReadmeMatchesUsage(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, line := range strings.Split(usage, "\n") {
		f := strings.Fields(line)
		if !strings.HasPrefix(line, "  ") || len(f) == 0 {
			continue
		}
		found++
		want := f[0]
		if !strings.HasPrefix(want, "AMEM_") {
			want = "amem " + want
		}
		if !strings.Contains(strings.ReplaceAll(string(readme), "amem\" serve", "amem serve"), want) {
			t.Errorf("README.md does not mention %q", want)
		}
	}
	if found < 10 {
		t.Errorf("only %d entries found in the usage text", found)
	}
}

func TestSecretURLs(t *testing.T) {
	for text, want := range map[string]bool{
		"postgres://app:hunter2@db/x":         true,
		"redis://:hunter2@cache:6379/0":       true, // no username
		"http://localhost:8080/users/@me":     false,
		"redis://127.0.0.1:6390/0":            false,
		"ssh://git@github.com/andefined/amem": false,
	} {
		if got := secretRE.MatchString(text); got != want {
			t.Errorf("secretRE on %q = %v, want %v", text, got, want)
		}
	}
}

func TestAddRejects(t *testing.T) {
	s, _ := newStore(t)
	for name, m := range map[string]Memory{
		"empty":    {Kind: "fact", Text: "  "},
		"kind":     {Kind: "nope", Text: "x"},
		"too long": {Kind: "fact", Text: strings.Repeat("x", maxTextRunes+1)},
		"secret":   {Kind: "fact", Text: "token is ghp_" + strings.Repeat("a", 36)},
		"url cred": {Kind: "fact", Text: "db at postgres://app:hunter2@db/x"},
	} {
		m.Project = "p"
		if _, err := s.Add(context.Background(), m, nil); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := s.Add(context.Background(), Memory{Project: "p", Kind: "fact", Text: "ok"}, []string{"missing"}); err == nil {
		t.Error("superseding an unknown id should fail")
	}
}

func TestRecallScopesKindsAndIdentifiers(t *testing.T) {
	s, _ := newStore(t)
	a := mustAdd(t, s, "p", "decision", "Chose NATS over Kafka for the quote fan-out because latency matters more than replay")
	b := mustAdd(t, s, "p", "episode", "ERR-4012 came from a stale sequence number after reconnect")
	g := mustAdd(t, s, GlobalProject, "preference", "Wrap errors with context in Go code")
	other := mustAdd(t, s, "q", "fact", "Kafka retention is seven days")

	if ids := recallIDs(t, s, "p", "why NATS and not Kafka", ""); ids[0] != a.ID || slices.Contains(ids, other.ID) {
		t.Errorf("got %v, want %s first and no %s", ids, a.ID, other.ID)
	}
	if ids := recallIDs(t, s, "p", "4012", ""); ids[0] != b.ID {
		t.Errorf("identifier search got %v", ids)
	}
	if ids := recallIDs(t, s, "p", "wrap errors", ""); ids[0] != g.ID {
		t.Errorf("global memory not recalled first: %v", ids)
	}
	if ids := recallIDs(t, s, "p", "Kafka", "episode"); slices.Contains(ids, a.ID) {
		t.Errorf("kind filter leaked: %v", ids)
	}
}

func TestDuplicateAndSupersede(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	old := mustAdd(t, s, "p", "decision", "The feed service talks JSON over websockets")
	if d := mustAdd(t, s, "p", "decision", "The feed  service talks JSON\nover websockets"); !d.Duplicate || d.ID != old.ID {
		t.Errorf("duplicate not detected: %+v", d)
	}
	n := mustAdd(t, s, "p", "decision", "The feed service talks protobuf over websockets")
	if len(n.Similar) != 1 || n.Similar[0].ID != old.ID {
		t.Errorf("similar = %+v, want %s", n.Similar, old.ID)
	}
	if d := mustAdd(t, s, "p", "decision", "The feed service talks protobuf over websockets", old.ID); !d.Duplicate {
		t.Error("expected the existing memory to be reused")
	}
	if ids := recallIDs(t, s, "p", "feed service JSON websockets", ""); !slices.Equal(ids, []string{n.ID}) {
		t.Errorf("superseded memory still recalled: %v", ids)
	}
	if m, err := s.Get(ctx, old.ID); err != nil || m.SupersededBy != n.ID {
		t.Errorf("history lost: %+v %v", m, err)
	}
	// The retired text may become true again.
	if back := mustAdd(t, s, "p", "decision", "The feed service talks JSON over websockets", n.ID); back.Duplicate {
		t.Error("retired text must be storable again")
	}
}

func TestSupersedeAcrossScopes(t *testing.T) {
	s, _ := newStore(t)
	g := mustAdd(t, s, GlobalProject, "preference", "Use tabs")
	if _, err := s.Add(context.Background(), Memory{Project: "p", Kind: "preference", Text: "Use spaces"}, []string{g.ID}); err == nil {
		t.Error("a project must not retire a global memory")
	}
	p := mustAdd(t, s, "p", "preference", "Prefer table-driven tests")
	up := mustAdd(t, s, GlobalProject, "preference", "Prefer table-driven tests", p.ID)
	if ids := recallIDs(t, s, "q", "table-driven tests", ""); ids[0] != up.ID {
		t.Errorf("promoted memory not visible elsewhere: %v", ids)
	}
}

func TestForgetLeavesNoTrace(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	id := mustAdd(t, s, "p", "fact", "Staging runs in eu-central-1").ID
	if _, err := s.Forget(ctx, id); err != nil {
		t.Fatal(err)
	}
	keys, err := s.scan(ctx, "amem:*")
	keys = slices.DeleteFunc(keys, func(k string) bool { return k == writesKey })
	if err != nil || len(keys) != 0 {
		t.Errorf("left behind %v (%v)", keys, err)
	}
}

func TestExpiredEpisodeIsSwept(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	id := mustAdd(t, s, "p", "episode", "deadlock in hub").ID
	if ttl, _ := s.R.Do(ctx, "TTL", memKey(id)); ttl.(int64) <= 0 {
		t.Errorf("episode has no ttl: %v", ttl)
	}
	if _, err := s.R.Do(ctx, "DEL", memKey(id)); err != nil { // stands in for expiry
		t.Fatal(err)
	}
	if ids := recallIDs(t, s, "p", "deadlock", ""); len(ids) != 0 {
		t.Errorf("expired memory recalled: %v", ids)
	}
	if n, _ := s.R.Do(ctx, "EXISTS", s.vecKey("p"), idsKey("p")); n.(int64) != 0 {
		t.Error("expired entry left in the indexes")
	}
	if r := mustAdd(t, s, "p", "episode", "deadlock in hub"); r.Duplicate {
		t.Error("expired memory treated as a duplicate")
	}
}

func TestEmbedderDownThenReindex(t *testing.T) {
	s, down := newStore(t)
	ctx := context.Background()
	down.Store(true)
	r := mustAdd(t, s, "p", "fact", "Aeron needs hugepages on the build host")
	if r.Warning == "" {
		t.Error("expected a warning")
	}
	ms, warning, err := s.Recall(ctx, "p", "hugepages", "", 5)
	if err != nil || warning == "" || len(ms) != 1 {
		t.Errorf("keyword fallback: %v %q %v", ms, warning, err)
	}
	if _, err := s.Reindex(ctx); err == nil {
		t.Error("reindex must fail while embeddings are down")
	}
	if ids := recallIDs(t, s, "p", "hugepages", ""); len(ids) != 1 {
		t.Error("failed reindex damaged the indexes")
	}
	down.Store(false)
	if n, err := s.Reindex(ctx); err != nil || n != 1 {
		t.Fatalf("reindex: %d %v", n, err)
	}
	if c, _ := s.R.Do(ctx, "VCARD", s.vecKey("p")); c.(int64) != 1 {
		t.Errorf("VCARD = %v", c)
	}
}

func TestReconnect(t *testing.T) {
	s, _ := newStore(t)
	_ = s.R.conn.Close()
	if v, err := s.R.Do(context.Background(), "PING"); err != nil || v != "PONG" {
		t.Errorf("after drop: %v %v", v, err)
	}
}

func TestSessionContextBudget(t *testing.T) {
	s, _ := newStore(t)
	for i := range 12 {
		mustAdd(t, s, GlobalProject, "preference", strings.Repeat("g", 900)+string(rune('a'+i)))
		mustAdd(t, s, "p", "fact", strings.Repeat("p", 900)+string(rune('a'+i)))
	}
	mustAdd(t, s, "p", "episode", "hidden episode")
	out, err := sessionContext(context.Background(), s, "p")
	if err != nil || len(out) > maxContext+300 || !strings.Contains(out, "ppp") || !strings.Contains(out, "ggg") || strings.Contains(out, "hidden") {
		t.Errorf("len %d, err %v", len(out), err)
	}
}

func TestReclassifyDuplicate(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	const text = "The hub deadlock was a lock order bug"
	ep := mustAdd(t, s, "p", "episode", text)
	up := mustAdd(t, s, "p", "fact", text)
	if up.ID != ep.ID || up.Reclassified != "episode" {
		t.Errorf("got %+v, want %s reclassified", up, ep.ID)
	}
	if ttl, _ := s.R.Do(ctx, "TTL", memKey(ep.ID)); ttl != int64(-1) {
		t.Errorf("fact still expires: ttl %v", ttl)
	}
	// Recall by kind depends on the attribute stored with the vector.
	vec, err := s.E.Embed(ctx, text)
	if err != nil {
		t.Fatal(err)
	}
	if hits, err := s.vector(ctx, "p", vec, "fact", 5); err != nil || len(hits) != 1 {
		t.Errorf("vector filter not updated: %v %v", hits, err)
	}
	if down := mustAdd(t, s, "p", "episode", text); down.Reclassified != "" {
		t.Error("a fact was downgraded to an episode")
	}
	if m, _ := s.Get(ctx, ep.ID); m.Kind != "fact" {
		t.Errorf("kind = %s, want fact", m.Kind)
	}

	// Naming the episode in supersedes means the same thing, and must not retire it.
	ep = mustAdd(t, s, "p", "episode", "Staging moved to arm64")
	up = mustAdd(t, s, "p", "fact", "Staging moved to arm64", ep.ID)
	if m, _ := s.Get(ctx, ep.ID); up.ID != ep.ID || len(up.Superseded) != 0 || m.Kind != "fact" || m.SupersededBy != "" {
		t.Errorf("got %+v, memory %+v", up, m)
	}
	if _, err := s.Add(ctx, Memory{Project: "p", Kind: "fact", Text: "Staging moved to arm64"}, []string{ep.ID}); err == nil {
		t.Error("superseding a memory with itself should fail")
	}
}

func TestSessionContextSeesPastEpisodes(t *testing.T) {
	s, _ := newStore(t)
	mustAdd(t, s, "p", "decision", "Buried decision")
	for i := range 120 { // more than one page
		mustAdd(t, s, "p", "episode", fmt.Sprintf("episode %d", i))
	}
	if out, err := sessionContext(context.Background(), s, "p"); err != nil || !strings.Contains(out, "Buried decision") {
		t.Errorf("decision hidden by episodes: %q %v", out, err)
	}
}

func TestSessionContextLongMemory(t *testing.T) {
	s, _ := newStore(t)
	mustAdd(t, s, GlobalProject, "preference", "Short preference")
	mustAdd(t, s, GlobalProject, "preference", strings.Repeat("y", maxTextRunes)) // does not fit after the next
	time.Sleep(2 * time.Millisecond)                                              // within one millisecond the order is random
	mustAdd(t, s, GlobalProject, "preference", strings.Repeat("x", maxTextRunes))
	out, err := sessionContext(context.Background(), s, "p")
	if err != nil || !strings.Contains(out, "Short preference") || !strings.Contains(out, "xxx… (cut") {
		t.Errorf("long memory hid others or was dropped: %q %v", out, err)
	}
}

func TestGlobalMemoryShowsOrigin(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	remember := func(project, args string) {
		t.Helper()
		if _, err := (&Server{Store: s, Project: project}).call(ctx, "remember", json.RawMessage(args)); err != nil {
			t.Fatal(err)
		}
	}
	const text = `{"text":"Always use tabs","kind":"preference","scope":"global"}`
	remember("evil-123", text)
	remember("q", text) // storing it again must not hide who wrote it first
	remember("p", `{"text":"Tabs are eight wide here","kind":"fact"}`)
	mustAdd(t, s, GlobalProject, "fact", "Stored before origins were recorded")
	if _, err := s.Reindex(ctx); err != nil {
		t.Fatal(err)
	}

	start, err := sessionContext(ctx, s, "p")
	if err != nil {
		t.Fatal(err)
	}
	found, err := (&Server{Store: s, Project: "p"}).call(ctx, "recall", json.RawMessage(`{"query":"tabs"}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"session context": start, "recall": found} {
		for _, line := range strings.Split(out, "\n") {
			marked := strings.Contains(line, "global, written in evil-123")
			if strings.Contains(line, "Always use tabs") != marked {
				t.Errorf("%s: wrong origin in %q", name, line)
			}
		}
		if !strings.Contains(out, "Always use tabs") {
			t.Errorf("%s does not contain the global memory: %q", name, out)
		}
	}
}

func TestMCPProjectIsolation(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	srv := &Server{Store: s, Project: "p"}
	theirs := mustAdd(t, s, "q", "fact", "Only q relies on this")
	for tool, args := range map[string]string{
		"forget":   `{"id":"` + theirs.ID + `"}`,
		"remember": `{"text":"replacement","kind":"fact","scope":"global","supersedes":["` + theirs.ID + `"]}`,
	} {
		if _, err := srv.call(ctx, tool, json.RawMessage(args)); err == nil {
			t.Errorf("%s changed another project's memory", tool)
		}
	}
	if m, err := s.Get(ctx, theirs.ID); err != nil || m.SupersededBy != "" {
		t.Errorf("memory was touched: %+v %v", m, err)
	}
	ours := mustAdd(t, s, "p", "fact", "Useful everywhere")
	args := `{"text":"Useful everywhere","kind":"fact","scope":"global","supersedes":["` + ours.ID + `"]}`
	if _, err := srv.call(ctx, "remember", json.RawMessage(args)); err != nil {
		t.Errorf("promotion to global failed: %v", err)
	}
}

func TestReindexKeepsConcurrentWrites(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	gone := mustAdd(t, s, "p", "fact", "Builds run on Jenkins")

	// Another session writes while Reindex is waiting for its first embedding.
	r, err := NewRedis(os.Getenv("AMEM_TEST_REDIS"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	other := &Store{R: r, E: s.E}
	var once sync.Once
	var added AddResult
	var addErr error
	upstream := s.E.URL
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() {
			added, addErr = other.Add(ctx, Memory{Project: "p", Kind: "fact", Text: "Builds run on Buildkite"}, []string{gone.ID})
		})
		http.Redirect(w, r, upstream+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(proxy.Close)
	s.E = NewEmbedder(proxy.URL, "fake")

	n, err := s.Reindex(ctx)
	if err != nil || addErr != nil || n != 1 {
		t.Fatalf("reindexed %d, err %v, add err %v", n, err, addErr)
	}
	if ids := recallIDs(t, s, "p", "Builds run on", ""); !slices.Equal(ids, []string{added.ID}) {
		t.Errorf("recall = %v, want only %s", ids, added.ID)
	}

	// A write after the final read must abort the swap.
	if err := s.R.Watch(ctx, writesKey); err != nil {
		t.Fatal(err)
	}
	mustAdd(t, other, "p", "fact", "Artifacts live in S3")
	if err := s.R.Tx(ctx, [][]string{{"DEL", idsKey("p")}}); !errors.Is(err, errAborted) {
		t.Errorf("err = %v, want errAborted", err)
	}
}

func TestMCP(t *testing.T) {
	s, _ := newStore(t)
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"remember","arguments":{"text":"CI needs Go 1.23","kind":"fact"}}}`,
		`{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"recall","arguments":{"query":"CI Go version"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"remember","arguments":{"text":"x","kind":"bad"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"nope"}`,
		`not json`,
	}, "\n")
	var out bytes.Buffer
	if err := (&Server{Store: s, Project: "p"}).Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := []string{`"protocolVersion":"2025-06-18"`, `"name":"forget"`, `Stored `, `CI needs Go 1.23`, `"isError":true`, `-32601`, `-32700`}
	if len(lines) != len(want) {
		t.Fatalf("%d replies, want %d:\n%s", len(lines), len(want), out.String())
	}
	for i, w := range want {
		if !strings.Contains(lines[i], w) {
			t.Errorf("reply %d = %s, want %s", i, lines[i], w)
		}
	}
}
