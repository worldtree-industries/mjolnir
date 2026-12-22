package middleware

import (
	"context"
	"log/slog"
	"slices"
	"sync"
)

// annotations are the attributes code handling one request has added to its
// log lines. One is created per request by [RequestLoggerWith] and shared,
// through the request context, by everything that runs inside it.
type annotations struct {
	mu    sync.Mutex
	attrs []slog.Attr
}

// Annotate adds attrs to the log lines the framework writes about the request
// ctx belongs to: the access line, a recovered panic's report, and httpx's
// lines about a problem. Use it for what is only learned while the request is
// handled, such as who the authenticated caller is.
//
// It may be called from any code handling the request, at any depth, and
// from several goroutines. An attribute replaces an earlier one with the same
// key. Attributes are written after the line's own fields and are not
// checked against them, so do not reuse a key such as "status" or "path".
//
// Annotate does nothing when ctx does not come from a request that passed
// through [RequestLogger]. A request that passed through two shares one set
// of annotations between them.
//
// The framework never annotates from request input by itself. Only annotate
// with values the application has verified, or that it would log anyway: a
// value copied from a header lets a client write to the log (ADR-0009).
func Annotate(ctx context.Context, attrs ...slog.Attr) {
	notes, ok := ctx.Value(annotationsKey).(*annotations)
	if !ok {
		return
	}

	notes.mu.Lock()
	defer notes.mu.Unlock()

	for _, attr := range attrs {
		existing := slices.IndexFunc(notes.attrs, func(added slog.Attr) bool { return added.Key == attr.Key })
		if existing < 0 {
			notes.attrs = append(notes.attrs, attr)
			continue
		}
		notes.attrs[existing] = attr
	}
}

// Annotations returns the attributes [Annotate] has added to the request ctx
// belongs to, in the order their keys were first added. The result is the
// caller's to keep. It is empty when there are none.
func Annotations(ctx context.Context) []slog.Attr {
	notes, ok := ctx.Value(annotationsKey).(*annotations)
	if !ok {
		return nil
	}

	notes.mu.Lock()
	defer notes.mu.Unlock()

	return slices.Clone(notes.attrs)
}
