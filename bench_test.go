package main

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"testing"
)

// The store benchmarks use a fake embedder, so they measure amem and Redis, not Ollama.

const benchText = "Chose NATS over Kafka for the quote fan-out in internal/feed/hub.go, see ERR-4012 and parseOrderBook"

func BenchmarkTokens(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Tokens(benchText)
	}
}

func BenchmarkReadReply(b *testing.B) {
	raw := "*200\r\n" + strings.Repeat("$12\r\nmy5q977be333\r\n", 200)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := readReply(bufio.NewReader(strings.NewReader(raw))); err != nil {
			b.Fatal(err)
		}
	}
}

// filled returns a store holding n memories in project "p".
func filled(b *testing.B, n int) *Store {
	b.Helper()
	s, _ := newStore(b)
	for i := range n {
		mustAdd(b, s, "p", Kinds[i%len(Kinds)], fmt.Sprintf("Service %d talks to queue%d through module%d", i, i%50, i%7))
	}
	b.ResetTimer()
	return s
}

func BenchmarkAdd(b *testing.B) {
	s := filled(b, 0)
	for i := 0; i < b.N; i++ {
		mustAdd(b, s, "p", "fact", fmt.Sprintf("%s run %d", benchText, i))
	}
}

func BenchmarkRecall(b *testing.B) {
	for _, n := range []int{100, 2000} {
		b.Run(fmt.Sprintf("memories=%d", n), func(b *testing.B) {
			s := filled(b, n)
			for i := 0; i < b.N; i++ {
				if _, _, err := s.Recall(context.Background(), "p", "which service talks to queue7", "", 8); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkSessionContext(b *testing.B) {
	s := filled(b, 2000)
	for i := 0; i < b.N; i++ {
		if _, err := sessionContext(context.Background(), s, "p"); err != nil {
			b.Fatal(err)
		}
	}
}
