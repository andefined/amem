package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"
)

// Embedder turns text into vectors through Ollama's /api/embed endpoint.
type Embedder struct {
	URL, Model string
	client     *http.Client
}

// NewEmbedder returns an embedder. The generous timeout covers a cold model load.
func NewEmbedder(url, model string) *Embedder {
	return &Embedder{URL: url, Model: model, client: &http.Client{Timeout: 30 * time.Second}}
}

// Embed returns text as a little-endian float32 blob, the format VADD FP32 expects.
func (e *Embedder) Embed(ctx context.Context, text string) (string, error) {
	body, err := json.Marshal(map[string]any{"model": e.Model, "input": text, "keep_alive": "30m"})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL+"/api/embed", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := e.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("embedding: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return "", fmt.Errorf("embedding: %s: %s", res.Status, bytes.TrimSpace(msg))
	}
	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("embedding: %w", err)
	}
	if len(out.Embeddings) != 1 || len(out.Embeddings[0]) == 0 {
		return "", errors.New("embedding: empty response")
	}
	blob := make([]byte, 0, 4*len(out.Embeddings[0]))
	for _, f := range out.Embeddings[0] {
		blob = binary.LittleEndian.AppendUint32(blob, math.Float32bits(f))
	}
	return string(blob), nil
}
