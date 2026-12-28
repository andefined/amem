# amem

Long-term memory for Claude Code locally. A simple Go MCP server, stores memories in Redis 8 and embeds them with Ollama. Nothing in amem calls a remote service. What it recalls does enter the Claude session, like any other context.

## Install

Needs Go 1.23+, Docker and [Ollama](https://ollama.com).

```bash
./scripts/start.sh          # Redis 8 on localhost:6390, Ollama and the bge-m3 model
go install .                # puts amem in $(go env GOPATH)/bin

claude mcp add --transport stdio --scope user amem -- "$(go env GOPATH)/bin/amem" serve
claude mcp list             # run it in a folder Claude Code already trusts
```

`start.sh` works on Linux and macOS. On Windows use `scripts\start.ps1`:

```powershell
powershell -ExecutionPolicy Bypass -File scripts\start.ps1
```

Add `--login` (Windows: `-Login`) to start everything at each login, and `--no-login`
(`-NoLogin`) to undo that.

The default model, `bge-m3`, is multilingual and handles Greek and English. `all-minilm`
is smaller but mainly English; to use it, set `AMEM_MODEL` before running the script.

## Load recent memories at session start

Merge this into `~/.claude/settings.json`, using the path printed by `echo "$(go env GOPATH)/bin/amem"`:

```json
{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup|clear|compact",
        "hooks": [
          { "type": "command", "command": "/ABSOLUTE/PATH/TO/amem context", "timeout": 5 }
        ]
      }
    ]
  }
}
```

It adds up to about 6,000 characters of recent decisions, facts and preferences. If Redis is down it prints nothing and the session starts normally.

## Tell Claude when to use it

The server already sends usage instructions. To make them stick, add this to `~/.claude/CLAUDE.md`:

```markdown
## Memory
- Before non-trivial work, call amem `recall` with the topic and any exact identifiers.
- After a decision, a hard-won fix or a stated preference, call `remember`, including the reason.
- If a memory is outdated, store the new one with `supersedes` instead of leaving both.
```

## How it behaves

| Kind | Kept | Loaded at start |
| --- | --- | --- |
| decision, fact, preference | until superseded or forgotten | yes, newest first |
| episode | 90 days | no, only through `recall` |

- **Scope:** per git repository, shared by its worktrees, plus a `global` scope.
  The project id comes from the repository path, so set `AMEM_PROJECT` if you
  move the repository.
- **Global memories** load in every project, so each one shows the project that wrote
  it (`written in myrepo-1a2b3c`). If one looks wrong, delete it with `amem forget <id>`.
- **Recall** merges vector similarity with keyword matching. Identifiers such as
  `ERR-4012` or `funcName` are indexed whole and in parts.
- **Near-duplicates** are never merged automatically. `remember` returns close
  matches and Claude decides whether to supersede them.
- **Identical text**, apart from spacing, is stored once. Storing it again as another kind changes the
  kind, so an episode can become a fact, but a lasting memory never becomes an episode.
- **Superseded** memories are kept in Redis but no longer recalled.
- **Credentials** in common formats are refused. This is a safety net, not a scanner.
- **Ollama down:** memories are stored and found by keyword. Run
  `amem reindex` afterwards to add the vectors.

## Commands

```bash
amem list              # what is stored for this repository
amem recall "why nats"
amem forget <id>
amem reindex           # after changing AMEM_MODEL
amem version
```

Settings: `AMEM_REDIS_URL`, `AMEM_OLLAMA_URL`, `AMEM_MODEL`, `AMEM_PROJECT`.

## Backup

```bash
docker compose exec redis redis-cli SAVE
docker compose cp redis:/data/dump.rdb ./amem-backup.rdb
```

### Restore

Redis ignores `dump.rdb` while the append-only file is on, so load it once with
that turned off. **`down -v` deletes the memories currently stored.**

```bash
docker compose down -v
docker compose create redis
docker compose cp ./amem-backup.rdb redis:/data/dump.rdb
docker compose run -d --rm --name amem-restore redis redis-server --appendonly no
docker exec amem-restore redis-cli DBSIZE                      # must not be 0
docker exec amem-restore redis-cli CONFIG SET appendonly yes
docker exec amem-restore redis-cli INFO persistence | grep aof_rewrite
# repeat the last line until in_progress and scheduled are both 0, then:
docker stop amem-restore
docker compose up -d
```

## Tests

`make test` starts a throwaway Redis container and removes it afterwards. To use
your own, set `AMEM_TEST_REDIS=redis://host:port/db`. **The tests flush that database.**

## Development

`make` lists every target. The main ones:

```bash
make hooks          # once per clone: enable the pre-commit hook
make fmt            # gofmt + goimports
make lint           # all linters, gosec included (make sec: only gosec)
make test           # all tests with the race detector
make fuzz           # fuzz the tokenizer, the Redis parser and the MCP input
make bench          # benchmarks; bench-save and bench-compare track changes
make check          # all of the above except bench and fuzz, plus security scans
```

The hook checks the staged files for credentials (gitleaks), formatting, lint and
gosec findings, an untidy `go.mod`, and runs the tests that need no Redis. The
linters and scanners are pinned in the `Makefile` and built into `./bin`.

## Releases

Merging a pull request into `main` runs CI and then publishes a GitHub release with
Linux, macOS and Windows binaries. Labels on the pull request choose the version:

| Label | Next version |
| --- | --- |
| none | patch |
| `release:minor` | minor |
| `release:major` | major |
| `release:skip` | no release |

The first release is `v0.1.0`. Direct pushes to `main` run CI but do not release by
themselves. Create the labels once per repository:

```bash
for l in minor major skip; do gh label create "release:$l"; done
```
