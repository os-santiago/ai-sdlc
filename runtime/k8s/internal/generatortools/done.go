package generatortools

import (
	"context"
	"errors"
	"os"
	"time"
)

// ErrGenerationDone is the cause of a WatchDone context that ended because
// the generation finished.
var ErrGenerationDone = errors.New("generation finished")

// DonePoll is how often WatchDone looks for the finished generation.
const DonePoll = 200 * time.Millisecond

// WatchDone returns a context that also ends, with cause ErrGenerationDone,
// once path exists. path is SCC's run summary (--summary-file), which SCC
// writes as the last step of every terminal path, before it returns from its
// session.
//
// The tools server must leave by itself at that point. SCC stops its MCP
// servers only from a process "exit" handler, and a live MCP child, with its
// stdio pipes open, keeps Node's event loop and so SCC itself alive: after a
// final answer SCC would never exit, and the generation would end only at the
// launcher's time bound (exit 124) with no candidate. Once this server exits,
// SCC sees the child close and exits normally with its own exit code. A
// generation is never waiting on a tool at that point: SCC writes the summary
// only after its last step has its result.
func WatchDone(ctx context.Context, path string, every time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			if _, err := os.Lstat(path); err == nil {
				cancel(ErrGenerationDone)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return ctx, func() { cancel(context.Canceled) }
}
