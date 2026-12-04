package push

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/aggregate"
	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
)

var ErrGone = errors.New("push subscription gone")

type Sender func(ctx context.Context, sub Subscription, payload []byte) error

type Dispatcher struct {
	Store     *Store
	Send      Sender
	Policy    *authorization.Cache
	Identity  func(string) (string, []string, bool)
	Projector authorization.Projector
}

func (d *Dispatcher) NotifyScoped(ctx context.Context, previous, current model.Snapshot) {
	if d == nil || d.Store == nil || d.Send == nil || previous.GeneratedAt.IsZero() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, sub := range d.Store.List() {
		if ctx.Err() != nil {
			return
		}
		if sub.SessionID == "" {
			continue
		}
		subject, groups, ok := d.Identity(sub.SessionID)
		if !ok || subject != sub.Sub {
			continue
		}
		access, err := d.Policy.Resolve(subject, groups)
		if err != nil || len(access.Read) == 0 {
			continue
		}
		events := authorization.Diff(d.Projector.Snapshot(previous, access), d.Projector.Snapshot(current, access))
		if payload := notification(events); payload != nil {
			d.send(ctx, sub, payload)
		}
	}
}

func (d *Dispatcher) Notify(ctx context.Context, events []aggregate.Event) {
	if d == nil || d.Store == nil || d.Send == nil {
		return
	}
	payload := notification(events)
	if payload == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, sub := range d.Store.List() {
		d.send(ctx, sub, payload)
	}
}

func notification(events []aggregate.Event) []byte {
	title, body, ok := Message(events)
	if !ok {
		return nil
	}
	payload, _ := json.Marshal(map[string]string{"title": title, "body": body, "url": "/wall"})
	return payload
}

func (d *Dispatcher) send(ctx context.Context, sub Subscription, payload []byte) {
	err := d.Send(ctx, sub, payload)
	if errors.Is(err, ErrGone) {
		if err := d.Store.delete(sub.Endpoint, "", false, &sub); err != nil {
			slog.Warn("push delete", "err", err)
		}
	} else if err != nil {
		slog.Warn("push send", "err", err)
	}
}
