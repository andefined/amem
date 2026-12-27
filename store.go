package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// GlobalProject holds memories that apply in every repository.
const GlobalProject = "global"

const (
	maxTextRunes = 2000
	maxSource    = 300
	episodeTTL   = 90 * 24 * time.Hour
	rrfK         = 60 // standard reciprocal rank fusion constant
)

// Kinds are the memory types an agent may write. Episodes expire; the rest do not.
var Kinds = []string{"decision", "fact", "preference", "episode"}

// Memory is one stored statement.
type Memory struct {
	ID, Project, Kind, Text, Source string
	Origin                          string // the project that wrote a global memory
	Created                         time.Time
	SupersededBy                    string
	Cosine                          float64 // set by vector search; NaN otherwise
}

// Store keeps memories in Redis. For each project it maintains:
//
//	amem:m:<id>                  hash        the memory, source of truth
//	amem:ids:<project>           sorted set  active ids by creation time
//	amem:dup:<project>           hash        text digest -> id
//	amem:tok:<project>:<token>   set         inverted keyword index
//	amem:vec:<model>:<project>   vector set  semantic index
//	amem:writes                  counter     bumped by every write, watched by Reindex
//
// Superseded memories leave every index but keep their hash, so history survives
// without ever being recalled. The indexes can be rebuilt with Reindex.
type Store struct {
	R *Redis
	E *Embedder
}

const writesKey = "amem:writes"

func memKey(id string) string           { return "amem:m:" + id }
func idsKey(p string) string            { return "amem:ids:" + p }
func dupKey(p string) string            { return "amem:dup:" + p }
func tokKey(p, t string) string         { return "amem:tok:" + p + ":" + t }
func (s *Store) vecKey(p string) string { return "amem:vec:" + s.E.Model + ":" + p }

// secretRE catches the credentials most likely to be pasted into a session.
// It is a safety net, not a scanner.
var secretRE = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY|\bAKIA[0-9A-Z]{16}\b|\bgh[pousr]_[A-Za-z0-9]{30,}|\bgithub_pat_[A-Za-z0-9_]{30,}|\bsk-[A-Za-z0-9_-]{20,}|\bxox[abprs]-[A-Za-z0-9-]{10,}|://[^/\s:@]*:[^/\s@]+@`)

// AddResult reports what Add did.
type AddResult struct {
	ID           string
	Duplicate    bool     // an identical memory already existed
	Reclassified string   // the previous kind, when a duplicate changed kind
	Superseded   []string // ids retired by this call
	Similar      []Memory // close neighbours the caller may want to supersede
	Warning      string   // set when the memory was stored without a vector
}

// Add stores a memory and retires the ones it supersedes, atomically.
func (s *Store) Add(ctx context.Context, m Memory, supersedes []string) (AddResult, error) {
	var res AddResult
	m.Text = strings.TrimSpace(m.Text)
	switch {
	case m.Text == "":
		return res, errors.New("text is empty")
	case utf8.RuneCountInString(m.Text) > maxTextRunes:
		return res, fmt.Errorf("text is over %d characters; store separate self-contained statements", maxTextRunes)
	case utf8.RuneCountInString(m.Source) > maxSource:
		return res, fmt.Errorf("source is over %d characters", maxSource)
	case !slices.Contains(Kinds, m.Kind):
		return res, fmt.Errorf("kind must be one of %s", strings.Join(Kinds, ", "))
	case secretRE.MatchString(m.Text) || secretRE.MatchString(m.Source):
		return res, errors.New("this looks like it contains a credential; not stored")
	}

	keys := []string{dupKey(m.Project)}
	for _, id := range supersedes {
		keys = append(keys, memKey(id))
	}
	embed := sync.OnceValues(func() (string, error) { return s.E.Embed(ctx, m.Text) })
	err := s.atomically(ctx, keys, func() (err error) {
		res, err = s.tryAdd(ctx, m, supersedes, embed)
		return err
	})
	return res, err
}

// atomically runs fn, which reads and then calls write, and runs it again if another
// session changed one of the keys in between.
func (s *Store) atomically(ctx context.Context, keys []string, fn func() error) error {
	defer s.R.Unwatch(ctx)
	for range 10 {
		s.R.Unwatch(ctx)
		if err := s.R.Watch(ctx, keys...); err != nil {
			return err
		}
		if err := fn(); !errors.Is(err, errAborted) {
			return err
		}
	}
	return errBusy
}

var errBusy = errors.New("other sessions kept writing; nothing was changed, try again")

func (s *Store) tryAdd(ctx context.Context, m Memory, supersedes []string, embed func() (string, error)) (AddResult, error) {
	var res AddResult
	var old []Memory
	for _, id := range supersedes {
		o, err := s.Get(ctx, id)
		if err != nil {
			return res, err
		}
		// A project memory may be promoted to global, but one project must not
		// retire a global memory that the others still rely on.
		if o.Project != m.Project && m.Project != GlobalProject {
			return res, fmt.Errorf("%s has a different scope; to replace a global memory, use scope global", id)
		}
		if o.SupersededBy != "" {
			return res, fmt.Errorf("%s was already superseded by %s", id, o.SupersededBy)
		}
		old = append(old, o)
		res.Superseded = append(res.Superseded, id)
	}

	dup, err := s.R.Do(ctx, "HGET", dupKey(m.Project), digest(m.Text))
	if err != nil {
		return res, err
	}
	if id, ok := dup.(string); ok {
		if err := s.R.Watch(ctx, memKey(id)); err != nil {
			return res, err
		}
		// The index entry can outlive an expired episode, so confirm the memory exists.
		if cur, err := s.Get(ctx, id); err == nil {
			// Storing the text again under another kind changes the kind, but a
			// lasting memory never turns into an episode that expires.
			reclassify := m.Kind != cur.Kind && m.Kind != "episode"
			if slices.Contains(supersedes, id) && !reclassify {
				return res, fmt.Errorf("the new text is identical to %s", id)
			}
			old = slices.DeleteFunc(old, func(o Memory) bool { return o.ID == id })
			res.Superseded = slices.DeleteFunc(res.Superseded, func(o string) bool { return o == id })
			res.ID, res.Duplicate = id, true
			var cmds [][]string
			if reclassify {
				res.Reclassified = cur.Kind
				cmds = append(cmds,
					[]string{"HSET", memKey(id), "kind", m.Kind},
					[]string{"PERSIST", memKey(id)},
					[]string{"VSETATTR", s.vecKey(m.Project), id, kindAttr(m.Kind)})
			}
			for _, o := range old {
				cmds = append(cmds, s.retireCmds(o, id)...)
			}
			return res, s.write(ctx, cmds)
		} else if !errors.Is(err, errNotFound) {
			return res, err
		}
	}

	vec, err := embed()
	if err != nil {
		res.Warning = "stored for keyword search only (" + err.Error() + "); run `amem reindex` once embeddings work"
	} else if near, err := s.vector(ctx, m.Project, vec, "", 4); err == nil {
		for _, h := range near {
			if h.cos < 0.6 || slices.Contains(supersedes, h.id) {
				continue
			}
			if n, err := s.Get(ctx, h.id); err == nil && len(res.Similar) < 3 {
				n.Cosine = h.cos
				res.Similar = append(res.Similar, n)
			}
		}
	}

	m.ID, m.Created = newID(), time.Now()
	cmds := [][]string{{"HSET", memKey(m.ID), "project", m.Project, "kind", m.Kind, "text", m.Text,
		"source", m.Source, "created", strconv.FormatInt(m.Created.UnixMilli(), 10)}}
	if m.Project == GlobalProject && m.Origin != "" {
		cmds = append(cmds, []string{"HSET", memKey(m.ID), "origin", m.Origin})
	}
	if m.Kind == "episode" {
		cmds = append(cmds, []string{"EXPIRE", memKey(m.ID), strconv.Itoa(int(episodeTTL.Seconds()))})
	}
	cmds = append(cmds, s.indexCmds(m, vec)...)
	for _, o := range old {
		cmds = append(cmds, s.retireCmds(o, m.ID)...)
	}
	if err := s.write(ctx, cmds); err != nil {
		return res, err
	}
	res.ID = m.ID
	return res, nil
}

// kindAttr is the vector set attribute that Recall filters on.
func kindAttr(kind string) string { return `{"kind":"` + kind + `"}` }

func (s *Store) indexCmds(m Memory, vec string) [][]string {
	cmds := [][]string{
		{"ZADD", idsKey(m.Project), strconv.FormatInt(m.Created.UnixMilli(), 10), m.ID},
		{"HSET", dupKey(m.Project), digest(m.Text), m.ID},
	}
	for _, t := range Tokens(m.Text) {
		cmds = append(cmds, []string{"SADD", tokKey(m.Project, t), m.ID})
	}
	if vec != "" {
		cmds = append(cmds, []string{"VADD", s.vecKey(m.Project), "FP32", vec, m.ID,
			"SETATTR", kindAttr(m.Kind)})
	}
	return cmds
}

func (s *Store) unindexCmds(m Memory) [][]string {
	cmds := [][]string{
		{"ZREM", idsKey(m.Project), m.ID},
		{"HDEL", dupKey(m.Project), digest(m.Text)},
		{"VREM", s.vecKey(m.Project), m.ID},
	}
	for _, t := range Tokens(m.Text) {
		cmds = append(cmds, []string{"SREM", tokKey(m.Project, t), m.ID})
	}
	return cmds
}

func (s *Store) retireCmds(m Memory, by string) [][]string {
	return append(s.unindexCmds(m), []string{"HSET", memKey(m.ID), "superseded_by", by})
}

// write applies cmds atomically and bumps the counter that tells a running
// Reindex to start over from the current state. The keys that cmds depend on must
// be under Watch.
func (s *Store) write(ctx context.Context, cmds [][]string) error {
	if len(cmds) == 0 {
		return nil
	}
	return s.R.Tx(ctx, append(cmds, []string{"INCR", writesKey}))
}

var errNotFound = errors.New("no memory with that id")

// Get loads one memory, superseded or not.
func (s *Store) Get(ctx context.Context, id string) (Memory, error) {
	ms, err := s.load(ctx, []string{id})
	if err != nil {
		return Memory{}, err
	}
	if len(ms) == 0 {
		return Memory{}, fmt.Errorf("%w: %s", errNotFound, id)
	}
	return ms[0], nil
}

// load fetches memories in order, leaving out ids that no longer exist.
func (s *Store) load(ctx context.Context, ids []string) ([]Memory, error) {
	cmds := make([][]string, len(ids))
	for i, id := range ids {
		cmds[i] = []string{"HGETALL", memKey(id)}
	}
	res, err := s.R.Pipe(ctx, cmds)
	if err != nil {
		return nil, err
	}
	var out []Memory
	for i, r := range res {
		kv := toStrings(r)
		if len(kv) == 0 {
			continue
		}
		m := Memory{ID: ids[i], Cosine: math.NaN()} //nolint:gosec // Pipe returns one reply per id
		for j := 0; j+1 < len(kv); j += 2 {
			switch v := kv[j+1]; kv[j] {
			case "project":
				m.Project = v
			case "kind":
				m.Kind = v
			case "text":
				m.Text = v
			case "source":
				m.Source = v
			case "origin":
				m.Origin = v
			case "superseded_by":
				m.SupersededBy = v
			case "created":
				ms, _ := strconv.ParseInt(v, 10, 64)
				m.Created = time.UnixMilli(ms)
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// Forget permanently deletes a memory and its index entries.
func (s *Store) Forget(ctx context.Context, id string) (Memory, error) {
	var m Memory
	err := s.atomically(ctx, []string{memKey(id)}, func() (err error) {
		if m, err = s.Get(ctx, id); err != nil {
			return err
		}
		cmds := [][]string{{"DEL", memKey(id)}}
		if m.SupersededBy == "" {
			cmds = append(s.unindexCmds(m), cmds...)
		}
		return s.write(ctx, cmds)
	})
	return m, err
}

// Each calls fn for the active memories of a project, newest first, until fn
// returns false.
func (s *Store) Each(ctx context.Context, project string, fn func(Memory) bool) error {
	const page = 100
	for start := 0; ; start += page {
		v, err := s.R.Do(ctx, "ZREVRANGE", idsKey(project), strconv.Itoa(start), strconv.Itoa(start+page-1))
		if err != nil {
			return err
		}
		ids := toStrings(v)
		ms, err := s.load(ctx, ids)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if !fn(m) {
				return nil
			}
		}
		if len(ids) < page {
			return nil
		}
	}
}

type hit struct {
	id  string
	cos float64
}

// Recall searches the project and the global scope by meaning and by keyword and
// merges the rankings with reciprocal rank fusion. The warning is non-empty when
// semantic search was unavailable and only keywords were used.
func (s *Store) Recall(ctx context.Context, project, query, kind string, limit int) ([]Memory, string, error) {
	if strings.TrimSpace(query) == "" {
		return nil, "", errors.New("query is empty")
	}
	if kind != "" && !slices.Contains(Kinds, kind) {
		return nil, "", fmt.Errorf("kind must be one of %s", strings.Join(Kinds, ", "))
	}
	depth := max(limit*4, 20)
	projects := []string{project}
	if project != GlobalProject {
		projects = append(projects, GlobalProject)
	}
	var warning string
	vec, err := s.E.Embed(ctx, query)
	if err != nil {
		warning = "semantic search unavailable, keyword matches only: " + err.Error()
	}

	var semantic, keyword []scored
	cosines := map[string]float64{}
	for _, p := range projects {
		if vec != "" {
			hits, err := s.vector(ctx, p, vec, kind, depth)
			if err != nil {
				return nil, "", err
			}
			for _, h := range hits {
				cosines[h.id] = h.cos
				semantic = append(semantic, scored{h.id, h.cos})
			}
		}
		kw, err := s.keyword(ctx, p, query)
		if err != nil {
			return nil, "", err
		}
		keyword = append(keyword, kw...)
	}

	fused := map[string]float64{}
	for _, list := range [][]scored{semantic, keyword} {
		sortScored(list)
		for rank, x := range list {
			fused[x.id] += 1 / float64(rrfK+rank+1)
		}
	}
	ranked := make([]scored, 0, len(fused))
	for id, sc := range fused {
		ranked = append(ranked, scored{id, sc})
	}
	sortScored(ranked)
	ids := make([]string, len(ranked))
	for i, x := range ranked {
		ids[i] = x.id
	}
	all, err := s.load(ctx, ids)
	if err != nil {
		return nil, "", err
	}
	if len(all) < len(ids) {
		s.sweep(ctx, projects, ids, all, query)
	}
	out := make([]Memory, 0, limit)
	for _, m := range all {
		if len(out) == limit {
			break
		}
		if kind != "" && m.Kind != kind {
			continue
		}
		if c, ok := cosines[m.ID]; ok {
			m.Cosine = c
		}
		out = append(out, m)
	}
	return out, warning, nil
}

type scored struct {
	id    string
	score float64
}

func sortScored(l []scored) {
	sort.Slice(l, func(i, j int) bool {
		if l[i].score != l[j].score {
			return l[i].score > l[j].score
		}
		return l[i].id > l[j].id // ids are time-ordered, so newer wins a tie
	})
}

func (s *Store) vector(ctx context.Context, project, vec, kind string, n int) ([]hit, error) {
	args := []string{"VSIM", s.vecKey(project), "FP32", vec, "WITHSCORES", "COUNT", strconv.Itoa(n)}
	if kind != "" {
		args = append(args, "FILTER", `.kind == "`+kind+`"`)
	}
	v, err := s.R.Do(ctx, args...)
	if err != nil {
		return nil, err
	}
	flat := toStrings(v)
	hits := make([]hit, 0, len(flat)/2)
	for i := 0; i+1 < len(flat); i += 2 {
		sim, err := strconv.ParseFloat(flat[i+1], 64)
		if err != nil {
			return nil, err
		}
		hits = append(hits, hit{flat[i], 2*sim - 1}) // VSIM maps cosine to 0..1
	}
	return hits, nil
}

// keyword scores memories by the summed rarity (IDF) of the query tokens they contain.
func (s *Store) keyword(ctx context.Context, project, query string) ([]scored, error) {
	toks := Tokens(query)
	cmds := [][]string{{"ZCARD", idsKey(project)}}
	for _, t := range toks {
		cmds = append(cmds, []string{"SMEMBERS", tokKey(project, t)})
	}
	res, err := s.R.Pipe(ctx, cmds)
	if err != nil {
		return nil, err
	}
	total, _ := res[0].(int64)
	sum := map[string]float64{}
	for _, r := range res[1:] {
		ids := toStrings(r)
		for _, id := range ids {
			sum[id] += math.Log(1 + float64(total)/float64(len(ids)))
		}
	}
	out := make([]scored, 0, len(sum))
	for id, sc := range sum {
		out = append(out, scored{id, sc})
	}
	return out, nil
}

// sweep removes index entries that point at expired episodes. Best effort: a
// leftover entry costs a little ranking work and is never returned.
func (s *Store) sweep(ctx context.Context, projects, ids []string, alive []Memory, query string) {
	live := map[string]bool{}
	for _, m := range alive {
		live[m.ID] = true
	}
	var cmds [][]string
	for _, id := range ids {
		if live[id] {
			continue
		}
		for _, p := range projects {
			cmds = append(cmds, []string{"VREM", s.vecKey(p), id}, []string{"ZREM", idsKey(p), id})
			for _, t := range Tokens(query) {
				cmds = append(cmds, []string{"SREM", tokKey(p, t), id})
			}
		}
	}
	_, _ = s.R.Pipe(ctx, cmds)
}

// Reindex rebuilds every index from the memory hashes. Run it after changing the
// embedding model or after memories were stored while embeddings were down.
//
// Other sessions may keep writing: the indexes are swapped in one transaction that
// only succeeds if nothing was written since the memories were last read.
func (s *Store) Reindex(ctx context.Context) (int, error) {
	defer s.R.Unwatch(ctx)
	vecs := map[string]string{} // by id; the text of a memory never changes
	for aborts := 0; aborts < 10; {
		s.R.Unwatch(ctx)
		if err := s.R.Watch(ctx, writesKey); err != nil {
			return 0, err
		}
		active, err := s.active(ctx)
		if err != nil {
			return 0, err
		}
		// Embed before touching the indexes, so a dead embedder cannot leave them
		// empty. It is slow, so read everything again afterwards.
		embedded := false
		for _, m := range active {
			if _, ok := vecs[m.ID]; ok {
				continue
			}
			if vecs[m.ID], err = s.E.Embed(ctx, m.Text); err != nil {
				return 0, err
			}
			embedded = true
		}
		if embedded {
			continue
		}
		var cmds [][]string
		for _, pat := range []string{"ids", "dup", "tok", "vec"} {
			keys, err := s.scan(ctx, "amem:"+pat+":*")
			if err != nil {
				return 0, err
			}
			for _, k := range keys {
				cmds = append(cmds, []string{"DEL", k})
			}
		}
		for _, m := range active {
			cmds = append(cmds, s.indexCmds(m, vecs[m.ID])...)
		}
		if len(cmds) == 0 {
			return 0, nil
		}
		err = s.R.Tx(ctx, cmds)
		if errors.Is(err, errAborted) {
			aborts++
			continue
		}
		return len(active), err
	}
	return 0, errBusy
}

// active loads every memory that has not been superseded, in all projects.
func (s *Store) active(ctx context.Context) ([]Memory, error) {
	keys, err := s.scan(ctx, "amem:m:*")
	if err != nil {
		return nil, err
	}
	for i, k := range keys {
		keys[i] = strings.TrimPrefix(k, "amem:m:")
	}
	var out []Memory
	for ids := range slices.Chunk(keys, 500) {
		ms, err := s.load(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			if m.SupersededBy == "" {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

func (s *Store) scan(ctx context.Context, pattern string) ([]string, error) {
	seen := map[string]bool{}
	cursor := "0"
	for {
		v, err := s.R.Do(ctx, "SCAN", cursor, "MATCH", pattern, "COUNT", "500")
		if err != nil {
			return nil, err
		}
		pair, ok := v.([]any)
		if !ok || len(pair) != 2 {
			return nil, errors.New("redis: malformed SCAN reply")
		}
		for _, k := range toStrings(pair[1]) {
			seen[k] = true
		}
		if cursor, _ = pair[0].(string); cursor == "0" || cursor == "" {
			break
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out, nil
}

// newID returns a short id that sorts by creation time.
func newID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return strconv.FormatInt(time.Now().UnixMilli(), 36) + hex.EncodeToString(b[:])
}

// digest identifies a text apart from its spacing. Case counts: `git branch -d` is
// not `git branch -D`.
func digest(text string) string {
	h := sha256.Sum256([]byte(strings.Join(strings.Fields(text), " ")))
	return hex.EncodeToString(h[:8])
}

// foldGreek drops accents and final sigma so that inflected queries still match.
var foldGreek = strings.NewReplacer("ά", "α", "έ", "ε", "ή", "η", "ί", "ι", "ό", "ο", "ύ", "υ", "ώ", "ω",
	"ϊ", "ι", "ΐ", "ι", "ϋ", "υ", "ΰ", "υ", "ς", "σ")

func isJoiner(r rune) bool { return strings.ContainsRune("_-./:", r) }

// Tokens splits text into unique lower-case search tokens. Identifiers are kept
// whole and also split into parts: "ERR-4012" gives err-4012, err and 4012, and
// "parseOrderBook" gives parseorderbook, parse, order and book.
func Tokens(text string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		t = foldGreek.Replace(strings.ToLower(t))
		if utf8.RuneCountInString(t) >= 2 && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, w := range strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !isJoiner(r)
	}) {
		w = strings.TrimFunc(w, isJoiner)
		add(w)
		for _, part := range strings.FieldsFunc(w, isJoiner) {
			add(part)
			rs, start := []rune(part), 0
			for i := 1; i < len(rs); i++ {
				if unicode.IsUpper(rs[i]) && unicode.IsLower(rs[i-1]) {
					add(string(rs[start:i]))
					start = i
				}
			}
			if start > 0 {
				add(string(rs[start:]))
			}
		}
	}
	return out
}
