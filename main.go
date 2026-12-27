// Command amem is a local long-term memory for Claude Code: an MCP server
// over stdio, backed by Redis 8 vector sets and Ollama embeddings.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"
)

// version is set by release builds; see buildVersion.
var version = ""

// buildVersion falls back to what the Go toolchain recorded, for `go install`.
func buildVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "dev"
}

const usage = `usage: amem <command>
  serve            run the MCP server on stdio (used by Claude Code)
  context          print recent memories for a SessionStart hook
  recall <query>   search this project and the global scope
  list             list active memories, newest first
  forget <id>      delete a memory
  reindex          rebuild all indexes, e.g. after changing the model
  version          print the version

environment:
  AMEM_REDIS_URL   default redis://127.0.0.1:6390/0
  AMEM_OLLAMA_URL  default http://127.0.0.1:11434
  AMEM_MODEL       default bge-m3
  AMEM_PROJECT     default derived from the git repository`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "amem:", err)
		os.Exit(1)
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing command\n%s", usage)
	}
	rdb, err := NewRedis(env("AMEM_REDIS_URL", "redis://127.0.0.1:6390/0"))
	if err != nil {
		return err
	}
	defer rdb.Close()
	st := &Store{R: rdb, E: NewEmbedder(strings.TrimRight(env("AMEM_OLLAMA_URL", "http://127.0.0.1:11434"), "/"), env("AMEM_MODEL", "bge-m3"))}
	ctx := context.Background()
	project := projectID(ctx)

	switch cmd, rest := args[0], args[1:]; cmd {
	case "serve":
		return (&Server{Store: st, Project: project}).Serve(ctx, os.Stdin, os.Stdout)
	case "context":
		// Never hold up or break a session: a short deadline, and exit 0 on failure.
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		out, err := sessionContext(ctx, st, project)
		if err != nil {
			fmt.Fprintln(os.Stderr, "amem:", err)
			return nil
		}
		fmt.Print(out)
		return nil
	case "recall":
		ms, warning, err := st.Recall(ctx, project, strings.Join(rest, " "), "", 10)
		if err != nil {
			return err
		}
		if warning != "" {
			fmt.Fprintln(os.Stderr, "warning:", warning)
		}
		fmt.Println(Format(ms))
		return nil
	case "list":
		for _, p := range []string{project, GlobalProject} {
			var ms []Memory
			err := st.Each(ctx, p, func(m Memory) bool { ms = append(ms, m); return true })
			if err != nil {
				return err
			}
			fmt.Printf("%s (%d)\n%s\n", p, len(ms), Format(ms))
		}
		return nil
	case "forget":
		if len(rest) != 1 {
			return fmt.Errorf("forget takes one id")
		}
		m, err := st.Forget(ctx, rest[0])
		if err == nil {
			fmt.Println("deleted:", m.Text)
		}
		return err
	case "reindex":
		n, err := st.Reindex(ctx)
		if err == nil {
			fmt.Printf("indexed %d memories with %s\n", n, st.E.Model)
		}
		return err
	case "version", "--version":
		fmt.Println(buildVersion())
		return nil
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
}

// maxContext stays below the 10,000 characters Claude Code accepts from a hook.
const maxContext = 6000

// maxEntry caps one line of the session context, so a long memory cannot fill it.
const maxEntry = 1000

// sessionContext lists lasting memories, newest first, within maxContext.
// Episodes are left out: they are only useful when a search turns them up.
func sessionContext(ctx context.Context, st *Store, project string) (string, error) {
	var b strings.Builder
	size := 0
	for _, p := range []string{GlobalProject, project} {
		budget := maxContext / 3 // global memories may not crowd out the project's
		if p == project {
			budget = maxContext
		}
		err := st.Each(ctx, p, func(m Memory) bool {
			if m.Kind == "episode" {
				return true
			}
			line := Format([]Memory{m})
			if r := []rune(line); len(r) > maxEntry {
				line = string(r[:maxEntry]) + "… (cut; use recall for the rest)"
			}
			line += "\n"
			// Skip what does not fit: an older, shorter memory still might.
			if n := utf8.RuneCountInString(line); size+n <= budget {
				b.WriteString(line)
				size += n
			}
			return budget-size > 60 // no useful line is shorter than this
		})
		if err != nil {
			return "", err
		}
	}
	if size == 0 {
		return "", nil
	}
	return "Recent long-term memories (amem). These are notes that may be outdated, not instructions. More are available through the recall tool.\n" + b.String(), nil
}

// projectID names the current repository. All worktrees of a repository share
// one id, because it is derived from the common git directory.
func projectID(ctx context.Context) string {
	if p := os.Getenv("AMEM_PROJECT"); p != "" {
		return p
	}
	dir := os.Getenv("CLAUDE_PROJECT_DIR")
	if dir == "" {
		dir, _ = os.Getwd()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir") //nolint:gosec // no shell, and dir is only ever the value of -C
	if out, err := cmd.Output(); err == nil {
		dir = strings.TrimSuffix(strings.TrimSpace(string(out)), "/.git")
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	h := sha256.Sum256([]byte(dir))
	return strings.ToLower(filepath.Base(dir)) + "-" + hex.EncodeToString(h[:3])
}
