package commitwriter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// CtxHook is the middleware side of a wrapped huma context.
type CtxHook interface {
	// Filter is called for every header the rest of the chain writes (replace is true for SetHeader, false for
	// AppendHeader), and reports whether the write goes through: false drops it, for a header the middleware owns.
	Filter(name, value string, replace bool) bool
	// CommitCtx writes the headers of the middleware to the context, once per response.
	CommitCtx(ctx huma.Context)
}

// shared is the state that a context and the contexts derived from it have in common.
type shared struct {
	hook CtxHook
	done bool
}

// hctx lets Context embed the huma context without the field shadowing its Context method.
type hctx = huma.Context

// Context is the huma context handed to the rest of the chain: the headers of the middleware are committed just before
// the status or the first body byte leaves, and header writes of the chain to names the middleware owns are dropped.
type Context struct {
	hctx

	st *shared
}

// CtxSlot is the storage of one wrapped context; a request state that is allocated anyway holds it by value. It is for
// one request, never reused.
type CtxSlot struct {
	ctx Context
	st  shared
}

// Wrap makes the slot the wrapper of ctx with the hook, and returns the context to hand on. It is called once.
func (s *CtxSlot) Wrap(ctx huma.Context, hook CtxHook) huma.Context {
	s.st.hook = hook
	s.ctx = Context{hctx: ctx, st: &s.st}

	return &s.ctx
}

// Finish commits the headers of a response that the rest of the chain did not start. It does nothing for one that was.
func (s *CtxSlot) Finish() { s.ctx.commit() }

func (c *Context) commit() {
	if !c.st.done {
		c.st.done = true
		c.st.hook.CommitCtx(c.hctx)
	}
}

// SetStatus commits the headers before the final status.
func (c *Context) SetStatus(code int) {
	if !startwriter.Interim(code) {
		c.commit()
	}

	c.hctx.SetStatus(code)
}

// SetHeader sets a header unless the middleware owns it.
func (c *Context) SetHeader(name, value string) {
	if c.st.hook.Filter(name, value, true) {
		c.hctx.SetHeader(name, value)
	}
}

// AppendHeader appends to a header unless the middleware owns it.
func (c *Context) AppendHeader(name, value string) {
	if c.st.hook.Filter(name, value, false) {
		c.hctx.AppendHeader(name, value)
	}
}

// Unwrap is the context behind this one: a middleware further out (the recovery) finds the header map of the response
// through it, and so can take back what a handler set.
func (c *Context) Unwrap() huma.Context { return c.hctx }

// ForgetHeaders is called when the response headers are reset (the recovery of a panic): it tells the hook that what it
// noted of the headers the chain wrote is void, when the hook keeps such a note.
func (c *Context) ForgetHeaders() {
	if f, ok := c.st.hook.(interface{ Forget() }); ok {
		f.Forget()
	}
}

// maxDepth bounds the walk through the wrapped contexts, so that a context that wraps itself cannot hang a request.
const maxDepth = 256

// ResponseHeader is the live header map of the response behind a huma context, found without an adapter import: the
// contexts that wrap another one offer Unwrap, and the context of an adapter hands out its [http.ResponseWriter] as
// the body writer. nil when the chain ends in a context that hides the writer.
func ResponseHeader(ctx huma.Context) http.Header {
	for range maxDepth {
		u, ok := ctx.(interface{ Unwrap() huma.Context })
		if !ok {
			break
		}

		next := u.Unwrap()
		if next == nil {
			break
		}

		ctx = next
	}

	hw, ok := ctx.BodyWriter().(interface{ Header() http.Header })
	if !ok {
		return nil
	}

	return hw.Header()
}

// WithContext keeps the wrapper for the contexts derived from this one.
func (c *Context) WithContext(ctx context.Context) huma.Context {
	return &Context{hctx: huma.WithContext(c.hctx, ctx), st: c.st}
}

// BodyWriter is the writer of the body: the first write commits the headers.
func (c *Context) BodyWriter() io.Writer { return body{c} }

type body struct{ c *Context }

func (b body) Write(p []byte) (int, error) {
	b.c.commit()

	return b.c.hctx.BodyWriter().Write(p) //nolint:wrapcheck // transparent pass-through of the writer error
}

// Flush flushes after the headers were committed, so that a stream keeps flushing.
func (b body) Flush() { _ = b.FlushError() }

// FlushError flushes the writer behind and returns what it reports ([http.ErrNotSupported] when it can not flush).
func (b body) FlushError() error {
	switch w := b.c.hctx.BodyWriter().(type) {
	case interface{ FlushError() error }:
		b.c.commit()

		err := w.FlushError()
		if errors.Is(err, http.ErrNotSupported) {
			b.c.st.done = false // nothing was sent: the headers are still the handler's to change
		}

		return err //nolint:wrapcheck // the writer's own error
	case http.Flusher:
		b.c.commit()
		w.Flush()

		return nil
	default:
		return fmt.Errorf("commitwriter: flush: %w", http.ErrNotSupported)
	}
}
