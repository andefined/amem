package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RedisError is an error reply sent by the server, as opposed to a network failure.
type RedisError string

func (e RedisError) Error() string { return "redis: " + string(e) }

// Redis is a minimal RESP2 client: one connection, opened lazily and serialized
// by a mutex. That is enough for a stdio server that serves a single agent.
type Redis struct {
	addr, user, pass string
	db               int

	mu   sync.Mutex
	conn net.Conn
	r    *bufio.Reader
}

// NewRedis parses redis://[user[:pass]@]host[:port][/db]. It does not connect.
func NewRedis(raw string) (*Redis, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "redis" || u.Hostname() == "" {
		return nil, errors.New("AMEM_REDIS_URL must look like redis://127.0.0.1:6390/0")
	}
	port := u.Port()
	if port == "" {
		port = "6379"
	}
	c := &Redis{addr: net.JoinHostPort(u.Hostname(), port), user: u.User.Username()}
	c.pass, _ = u.User.Password()
	if p := strings.Trim(u.Path, "/"); p != "" {
		if c.db, err = strconv.Atoi(p); err != nil {
			return nil, fmt.Errorf("bad redis db %q", p)
		}
	}
	return c, nil
}

// Do runs one command. Replies are string, int64, []any or nil.
func (c *Redis) Do(ctx context.Context, args ...string) (any, error) {
	res, err := c.pipeline(ctx, [][]string{args})
	if err != nil {
		return nil, err
	}
	if e, ok := res[0].(RedisError); ok {
		return nil, e
	}
	return res[0], nil
}

// Pipe sends several commands in one round trip. The first error reply fails the call.
func (c *Redis) Pipe(ctx context.Context, cmds [][]string) ([]any, error) {
	if len(cmds) == 0 {
		return nil, nil
	}
	res, err := c.pipeline(ctx, cmds)
	if err != nil {
		return nil, err
	}
	for _, r := range res {
		if e, ok := r.(RedisError); ok {
			return nil, e
		}
	}
	return res, nil
}

// errAborted means a key under WATCH changed, so the transaction did nothing.
var errAborted = errors.New("redis: transaction aborted")

// Tx runs cmds atomically inside MULTI/EXEC. Redis does not roll back a command
// that fails at execution time, so callers must validate their inputs first.
func (c *Redis) Tx(ctx context.Context, cmds [][]string) error {
	all := make([][]string, 0, len(cmds)+2)
	all = append(all, []string{"MULTI"})
	all = append(all, cmds...)
	all = append(all, []string{"EXEC"})
	res, err := c.Pipe(ctx, all)
	if err != nil {
		return err
	}
	replies, ok := res[len(res)-1].([]any)
	if !ok {
		return errAborted
	}
	for _, r := range replies {
		if e, ok := r.(RedisError); ok {
			return e
		}
	}
	return nil
}

// Close drops the connection.
func (c *Redis) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop()
}

func (c *Redis) drop() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

// pipeline retries once on a reused connection, which may have died while idle.
// Every write this program issues is safe to repeat: all are idempotent except the
// write counter, where an extra increment changes nothing that matters.
func (c *Redis) pipeline(ctx context.Context, cmds [][]string) ([]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	reused := c.conn != nil
	res, err := c.try(ctx, cmds)
	if err != nil && reused && ctx.Err() == nil {
		res, err = c.try(ctx, cmds)
	}
	return res, err
}

func (c *Redis) try(ctx context.Context, cmds [][]string) ([]any, error) {
	if c.conn == nil {
		if err := c.dial(ctx); err != nil {
			c.drop()
			return nil, fmt.Errorf("cannot reach redis at %s: %w", c.addr, err)
		}
	}
	res, err := c.exchange(ctx, cmds)
	if err != nil {
		c.drop()
		return nil, fmt.Errorf("redis: %w", err)
	}
	return res, nil
}

func (c *Redis) dial(ctx context.Context) error {
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return err
	}
	c.conn, c.r = conn, bufio.NewReader(conn)
	var setup [][]string
	switch {
	case c.pass != "" && c.user != "":
		setup = append(setup, []string{"AUTH", c.user, c.pass})
	case c.pass != "":
		setup = append(setup, []string{"AUTH", c.pass})
	}
	if c.db != 0 {
		setup = append(setup, []string{"SELECT", strconv.Itoa(c.db)})
	}
	if len(setup) == 0 {
		return nil
	}
	res, err := c.exchange(ctx, setup)
	if err != nil {
		return err
	}
	for _, r := range res {
		if e, ok := r.(RedisError); ok {
			return e
		}
	}
	return nil
}

func (c *Redis) exchange(ctx context.Context, cmds [][]string) ([]any, error) {
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, cmd := range cmds {
		fmt.Fprintf(&b, "*%d\r\n", len(cmd))
		for _, a := range cmd {
			fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
		}
	}
	if _, err := io.WriteString(c.conn, b.String()); err != nil {
		return nil, err
	}
	out := make([]any, len(cmds))
	for i := range out {
		v, err := readReply(c.r)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// readReply parses one RESP2 reply. Error replies come back as RedisError values
// so that errors nested in an EXEC array are not lost.
func readReply(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || line[len(line)-2] != '\r' {
		return nil, fmt.Errorf("malformed reply %q", line)
	}
	body := line[1 : len(line)-2]
	switch line[0] {
	case '+':
		return body, nil
	case '-':
		return RedisError(body), nil
	case ':':
		return strconv.ParseInt(body, 10, 64)
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil || n < 0 {
			return nil, err
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil || n < 0 {
			return nil, err
		}
		arr := make([]any, n)
		for i := range arr {
			if arr[i], err = readReply(r); err != nil {
				return nil, err
			}
		}
		return arr, nil
	}
	return nil, fmt.Errorf("unexpected reply type %q", line[0])
}

// toStrings flattens an array reply into strings, skipping nils.
func toStrings(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
