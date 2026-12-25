// Package shop is an ordinary program that uses ReLab: three handlers and the
// shop they act on. It imports only ReLab's public packages.
package shop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alexou8/relab/sdk"
)

// Shop stands in for the systems the handlers call. It keeps everything in
// files, because the handlers run in processes that get killed and nothing in
// memory survives that.
type Shop struct{ dir string }

// Open returns the shop kept in a directory.
func Open(dir string) (Shop, error) {
	if dir == "" {
		return Shop{}, errors.New("shop: no directory was given")
	}
	for _, kind := range []string{"charges", "reservations"} {
		if err := os.MkdirAll(filepath.Join(dir, kind), 0o750); err != nil {
			return Shop{}, fmt.Errorf("shop: %w", err)
		}
	}
	return Shop{dir}, nil
}

// record stores one fact under a key and reports whether it was there already.
func (s Shop) record(kind, key string) (existed bool, err error) {
	name := sha256.Sum256([]byte(key))
	f, err := os.OpenFile(filepath.Join(s.dir, kind, hex.EncodeToString(name[:])),
		os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("shop: %w", err)
	}
	return false, f.Close()
}

// Count returns how many charges or reservations were ever made.
func (s Shop) Count(kind string) (int, error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, kind))
	return len(entries), err
}

// Registry returns the handlers, acting on this shop.
func (s Shop) Registry() (*sdk.Registry, error) {
	reg := sdk.NewRegistry()
	for name, handler := range map[string]sdk.Handler{
		"reserve": s.reserve, "reserve_hopefully": s.reserveHopefully,
		"charge": s.charge, "receipt": s.receipt,
	} {
		if err := reg.Handle(name, handler); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// reserve puts the goods aside, and knows its own reservation when it sees it.
func (s Shop) reserve(ctx context.Context, tc *sdk.TaskContext) (any, error) {
	return tc.Do(ctx, "reserve", func(context.Context) (any, error) {
		existed, err := s.record("reservations", tc.RunID.String())
		if existed {
			return sdk.Deduplicated("reserved"), err
		}
		return "reserved", err
	})
}

// reserveHopefully has a bug. It treats a reservation that is already there as
// somebody else's, which is right until a worker dies between making one and
// recording it. The retry then finds the order's own reservation and gives up
// for good. Nothing is duplicated and no unit test of the handler sees it.
func (s Shop) reserveHopefully(ctx context.Context, tc *sdk.TaskContext) (any, error) {
	return tc.Do(ctx, "reserve", func(context.Context) (any, error) {
		existed, err := s.record("reservations", tc.RunID.String())
		if existed {
			return nil, sdk.Permanent(errors.New("the goods are already reserved"))
		}
		return "reserved", err
	})
}

// charge sends the provider an idempotency key, and says so when the provider
// recognises it.
func (s Shop) charge(ctx context.Context, tc *sdk.TaskContext) (any, error) {
	return tc.Do(ctx, "charge", func(context.Context) (any, error) {
		repeated, err := s.record("charges", sdk.IdempotencyKey(tc.RunID, tc.TaskName, "charge"))
		if repeated {
			return sdk.Deduplicated("charged"), err
		}
		return "charged", err
	})
}

func (s Shop) receipt(_ context.Context, tc *sdk.TaskContext) (any, error) {
	var charged string
	if err := tc.Input("charge", &charged); err != nil {
		return nil, sdk.Permanent(err)
	}
	tc.Emit("receipt.txt", "text/plain", []byte(charged))
	return nil, nil
}
