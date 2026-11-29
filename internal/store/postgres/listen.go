package postgres

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// NotifyChannel is the Postgres channel AppendEvents notifies on commit.
const NotifyChannel = "righq_events"

// Listener holds a node's single LISTEN connection and wakes subscribers.
type Listener struct {
	mu     sync.Mutex
	subs   map[int]chan struct{}
	next   int
	closed bool
}

// Listen starts the node's single LISTEN connection. It runs until ctx ends.
// A nil log discards.
func (s *Store) Listen(ctx context.Context, log *slog.Logger) *Listener {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	l := &Listener{subs: map[int]chan struct{}{}}
	cfg := s.pool.Config().ConnConfig.Copy()
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["application_name"] = "righq-listen"
	go l.run(ctx, cfg, log)
	return l
}

// Subscribe returns a wake channel (buffer 1) and an idempotent cancel. After
// the listener stops the channel is already closed.
func (l *Listener) Subscribe() (<-chan struct{}, func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ch := make(chan struct{}, 1)
	if l.closed {
		close(ch)
		return ch, func() {}
	}
	id := l.next
	l.next++
	l.subs[id] = ch
	return ch, func() {
		l.mu.Lock()
		delete(l.subs, id)
		l.mu.Unlock()
	}
}

func (l *Listener) wake() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ch := range l.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (l *Listener) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for id, ch := range l.subs {
		close(ch)
		delete(l.subs, id)
	}
}

const (
	listenMinBackoff = 100 * time.Millisecond
	listenMaxBackoff = 5 * time.Second
)

func (l *Listener) run(ctx context.Context, cfg *pgx.ConnConfig, log *slog.Logger) {
	defer l.stop()
	backoff := listenMinBackoff
	for ctx.Err() == nil {
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err == nil {
			_, err = conn.Exec(ctx, "listen "+NotifyChannel)
			if err == nil {
				backoff = listenMinBackoff
				// Notifications may have been missed before LISTEN took hold.
				l.wake()
				for err == nil {
					_, err = conn.WaitForNotification(ctx)
					if err == nil {
						l.wake()
					}
				}
			}
			cc, cancel := context.WithTimeout(context.Background(), time.Second)
			conn.Close(cc)
			cancel()
		}
		if ctx.Err() != nil {
			return
		}
		log.Warn("listen connection lost; reconnecting", "err", err.Error(), "retry_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > listenMaxBackoff {
			backoff = listenMaxBackoff
		}
	}
}
