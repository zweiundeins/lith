package backup

import (
	"context"
	"log/slog"

	"github.com/superfly/ltx"
)

// adoptedMsg is Litestream's warning at every start on a replica whose
// oldest WAL segments are gone, as lith's pruning leaves it.
const adoptedMsg = "snapshot baseline adopted; historical continuity abandoned"

// prunedHandler logs adoptedMsg as information when the gap runs from the
// first segment on, where pruning deletes, and a snapshot covers it. Any
// other gap stays a warning.
type prunedHandler struct{ slog.Handler }

func (h prunedHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level != slog.LevelWarn || r.Message != adoptedMsg {
		return h.Handler.Handle(ctx, r)
	}
	txids := map[string]ltx.TXID{}
	r.Attrs(func(a slog.Attr) bool {
		if id, err := ltx.ParseTXID(a.Value.String()); err == nil {
			txids[a.Key] = id
		}
		return true
	})
	first, snapshot := txids["actual_txid"], txids["snapshot_max_txid"]
	if txids["expected_txid"] != 2 || first == 0 || snapshot < first-1 {
		return h.Handler.Handle(ctx, r)
	}
	if !h.Handler.Enabled(ctx, slog.LevelInfo) {
		return nil
	}
	info := slog.NewRecord(r.Time, slog.LevelInfo, "backup: the replica's oldest WAL segments are pruned; a snapshot covers them", r.PC)
	info.AddAttrs(slog.String("first_txid", first.String()), slog.String("snapshot_txid", snapshot.String()))
	return h.Handler.Handle(ctx, info)
}

func (h prunedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return prunedHandler{h.Handler.WithAttrs(attrs)}
}

func (h prunedHandler) WithGroup(name string) slog.Handler {
	return prunedHandler{h.Handler.WithGroup(name)}
}
