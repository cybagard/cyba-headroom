package samples

import (
	"log/slog"
	"time"

	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// Writer appends samples to one JSONL file per local day. The daemon offers
// it every published snapshot; a sample offered while it is busy with the
// one before is dropped.
type Writer = DayWriter[*protocol.Snapshot]

// NewWriter returns a writer into dir that keeps retention's worth of days.
func NewWriter(dir string, retention time.Duration, log *slog.Logger) *Writer {
	return NewDayWriter("samples", dir, retention, 1, func(s *protocol.Snapshot) (any, time.Time) {
		return FromSnapshot(s), s.CollectedAt
	}, log)
}
