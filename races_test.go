package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// proxied returns a store whose Redis traffic passes through a proxy. The first time
// a request contains trigger, the proxy calls fn before forwarding it; if fn returns
// false it cuts the connection instead.
func proxied(t *testing.T, s *Store, trigger string, fn func() bool) *Store {
	t.Helper()
	u, err := url.Parse(os.Getenv("AMEM_TEST_REDIS"))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	target := u.Host
	var once sync.Once
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target) //nolint:gosec,noctx // the test Redis
			if err != nil {
				_ = client.Close()
				return
			}
			go func() {
				defer func() { _ = client.Close(); _ = server.Close() }()
				buf := make([]byte, 1<<20)
				for {
					n, err := client.Read(buf)
					if err != nil {
						return
					}
					keep := true
					if bytes.Contains(buf[:n], []byte(trigger)) {
						once.Do(func() { keep = fn() })
					}
					if !keep {
						return
					}
					if _, err := server.Write(buf[:n]); err != nil {
						return
					}
				}
			}()
			go func() {
				defer func() { _ = client.Close() }()
				buf := make([]byte, 1<<16)
				for {
					n, err := server.Read(buf)
					if err != nil {
						return
					}
					if _, err := client.Write(buf[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	u.Host = ln.Addr().String()
	r, err := NewRedis(u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return &Store{R: r, E: s.E}
}

func activeIDs(t *testing.T, s *Store, project string) []string {
	t.Helper()
	var ids []string
	if err := s.Each(context.Background(), project, func(m Memory) bool { ids = append(ids, m.ID); return true }); err != nil {
		t.Fatal(err)
	}
	return ids
}

// Another session writes just before the index swap; the swap must not hide it.
func TestReindexSwapIsGuarded(t *testing.T) {
	for name, keep := range map[string]bool{"connection kept": true, "connection lost": false} {
		t.Run(name, func(t *testing.T) {
			s, _ := newStore(t)
			mustAdd(t, s, "p", "fact", "First memory")
			p := proxied(t, s, "MULTI", func() bool {
				if _, err := s.Add(context.Background(), Memory{Project: "p", Kind: "fact", Text: "Second memory"}, nil); err != nil {
					t.Error(err)
				}
				return keep
			})
			n, err := p.Reindex(context.Background())
			if keep && (err != nil || n != 2) {
				t.Errorf("reindexed %d, %v; want 2", n, err)
			}
			if !keep && err == nil {
				t.Error("a lost connection must be reported")
			}
			if ids := activeIDs(t, s, "p"); len(ids) != 2 {
				t.Errorf("%d memories listed, want 2", len(ids))
			}
		})
	}
}

func TestConcurrentSupersede(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	old := mustAdd(t, s, "p", "decision", "Use A")
	p := proxied(t, s, "MULTI", func() bool {
		mustAdd(t, s, "p", "decision", "Use B", old.ID)
		return true
	})
	if _, err := p.Add(ctx, Memory{Project: "p", Kind: "decision", Text: "Use C"}, []string{old.ID}); err == nil {
		t.Error("the second session must learn that the memory was already superseded")
	}
	if ids := activeIDs(t, s, "p"); len(ids) != 1 {
		t.Errorf("%d active decisions, want 1", len(ids))
	}
}

func TestSupersededTwice(t *testing.T) {
	s, _ := newStore(t)
	old := mustAdd(t, s, "p", "decision", "Use A")
	mustAdd(t, s, "p", "decision", "Use B", old.ID)
	if _, err := s.Add(context.Background(), Memory{Project: "p", Kind: "decision", Text: "Use C"}, []string{old.ID}); err == nil {
		t.Error("expected an error")
	}
}

func TestCaseMatters(t *testing.T) {
	s, _ := newStore(t)
	old := mustAdd(t, s, "p", "fact", "Clean up with git branch -d")
	if r := mustAdd(t, s, "p", "fact", "Clean up with git branch -D", old.ID); r.Duplicate {
		t.Error("a change of case was dropped as a duplicate")
	}
}

func TestSourceIsChecked(t *testing.T) {
	s, _ := newStore(t)
	for name, src := range map[string]string{
		"too long": strings.Repeat("s", maxSource+1),
		"secret":   "AKIA" + strings.Repeat("A", 16),
	} {
		if _, err := s.Add(context.Background(), Memory{Project: "p", Kind: "fact", Text: "x " + name, Source: src}, nil); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestTxReportsFailedCommand(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if err := s.R.Tx(ctx, [][]string{{"SET", "k", "v"}}); !errors.Is(err, errAborted) {
		t.Errorf("without a watch: %v, want errAborted", err)
	}
	if err := s.R.Watch(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	var re RedisError
	if err := s.R.Tx(ctx, [][]string{{"SET", "k", "v"}, {"SADD", "k", "x"}}); !errors.As(err, &re) {
		t.Errorf("err = %v, want a redis error", err)
	}
}

func TestRedisAuth(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if _, err := s.R.Do(ctx, "ACL", "SETUSER", "amemtest", "on", ">pw", "~*", "+@all"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.R.Do(ctx, "ACL", "DELUSER", "amemtest") })
	for pass, ok := range map[string]bool{"pw": true, "wrong": false} {
		u, _ := url.Parse(os.Getenv("AMEM_TEST_REDIS"))
		u.User = url.UserPassword("amemtest", pass)
		r, err := NewRedis(u.String())
		if err != nil {
			t.Fatal(err)
		}
		who, err := r.Do(ctx, "ACL", "WHOAMI")
		if (err == nil) != ok || (ok && who != "amemtest") {
			t.Errorf("password %q: %v %v", pass, who, err)
		}
		r.Close()
	}
}

func TestBatch(t *testing.T) {
	var out bytes.Buffer
	in := `[{"id":1,"method":"ping"},{"method":"notifications/initialized"},{"id":2,"method":"ping"}]` + "\n" +
		`[{"method":"notifications/initialized"}]` + "\n[]\n"
	if err := (&Server{}).Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "[") || strings.Count(lines[0], `"result"`) != 2 || !strings.Contains(lines[1], "-32600") {
		t.Errorf("got %q", lines)
	}
}

// git runs git in dir, without the settings of the person running the tests.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) //nolint:gosec,noctx // test
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestWorktreesShareAProject(t *testing.T) {
	dir := t.TempDir()
	repo, tree := filepath.Join(dir, "repo"), filepath.Join(dir, "tree")
	git(t, dir, "init", "-q", repo)
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "x")
	git(t, repo, "worktree", "add", "-q", tree)
	t.Setenv("AMEM_PROJECT", "")
	id := func(d string) string {
		t.Setenv("CLAUDE_PROJECT_DIR", d)
		return projectID(context.Background())
	}
	if a, b := id(repo), id(tree); a != b || !strings.HasPrefix(a, "repo-") {
		t.Errorf("repository %q, worktree %q", a, b)
	}
	if id(repo) == id(dir) {
		t.Error("different directories share an id")
	}
}

func TestReleaseVersion(t *testing.T) {
	dir := t.TempDir()
	repo, bin := filepath.Join(dir, "repo"), filepath.Join(dir, "bin")
	for _, d := range []string{filepath.Join(repo, "scripts"), bin} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"release-version.sh", "next-version.sh"} {
		b, err := os.ReadFile(filepath.Join("scripts", f)) //nolint:gosec // fixed names
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "scripts", f), b, 0o700); err != nil { //nolint:gosec // must be executable
			t.Fatal(err)
		}
	}
	// A commit's subject stands in for GitHub's reply: "pr <number> <labels>".
	fake := "#!/bin/sh\n[ -z \"$GH_FAIL\" ] || exit 1\nsha=${2%/pulls}; sha=${sha##*/}\n" +
		"git log -1 --format=%s \"$sha\" | awk '$1 == \"pr\" { print $2 \"\\t\" $3 }'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0o700); err != nil { //nolint:gosec // must be executable
		t.Fatal(err)
	}
	commit := func(msg string) { git(t, repo, "commit", "-q", "--allow-empty", "-m", msg) }
	version := func(env ...string) (string, error) {
		cmd := exec.Command(filepath.Join(repo, "scripts", "release-version.sh")) //nolint:gosec,noctx // test
		cmd.Env = append(os.Environ(), append(env, "PATH="+bin+":"+os.Getenv("PATH"), "GITHUB_REPOSITORY=o/r")...)
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	want := func(step, v string) {
		t.Helper()
		if got, err := version(); err != nil || got != v {
			t.Errorf("%s: %q %v, want %q", step, got, err, v)
		}
	}

	git(t, dir, "init", "-q", "-b", "main", repo)
	commit("direct push")
	want("direct push", "")
	commit("pr 1")
	want("first release", "v0.1.0")
	git(t, repo, "tag", "v0.1.0")
	git(t, repo, "tag", "v0.2.0-rc1")
	want("already released", "")
	commit("pr 2")
	want("unlabelled, ignoring the rc tag", "v0.1.1")
	commit("pr 3 release:minor")
	want("includes the unreleased one", "v0.2.0")
	if out, err := version("GH_FAIL=1"); err == nil || out != "" {
		t.Errorf("a failing API call gave %q %v", out, err)
	}
	git(t, repo, "tag", "v0.2.0")
	git(t, repo, "checkout", "-q", "HEAD~1")
	want("re-run of an older commit", "")
}
