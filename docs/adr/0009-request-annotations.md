# The framework's request lines carry what the application verified

## Status

Accepted.

## Context

The access line is written by `RequestLogger`, in the framework stack, outside every app middleware. What an application learns while handling a request, above all who the authenticated caller is, is learned inside. A context carries values inwards only: middleware that verifies a caller and calls `next` with a derived context leaves the logger looking at the context it started with.

The first application to need this was nidhogg's client, whose middleware verifies a service's token. It could not put the caller on the access line, so it wrote a second line for every request, and the caller was absent from the two other lines the framework writes about a request: a recovered panic's report and `httpx`'s line about a 5xx.

## Decision

- **`middleware.Annotate(ctx, attrs...)` adds attributes to the framework's lines about the request `ctx` belongs to.** `RequestLoggerWith` gives each request a holder on its context before calling `next`; `Annotate` writes to it and `middleware.Annotations(ctx)` reads it. It works from any depth and from several goroutines of one request.
- **Three lines carry annotations**: the access line, the recoverer's `panic recovered`, and every line `httpx.Handler` writes about a problem. These are the lines that already carry `request_id`.
- **An attribute replaces an earlier one with the same key**, where the key first appeared, so a line never repeats a key the application set twice.
- **Annotations follow the line's own fields and are not checked against them.** Reusing a key such as `status` writes that key twice. The framework does not rename, drop or reject it.
- **Nested loggers share one set of annotations.** `RequestLoggerWith` reuses the holder of a logger further out, so an application that mounts a second logger inside the framework's doesn't hide annotations from the framework's lines.
- **`Annotate` does nothing without the logger.** Code that annotates also runs in tests and jobs, where there is no access line to add to.
- **The framework never annotates from request input.** This keeps ADR-0007: nothing a client sends reaches the log because the framework put it there. What an application annotates is its own decision, and the documentation says to annotate only with values it has verified or would log anyway.
- **No field is named by the framework.** `caller` is a convention of the applications that set it, not a field mjolnir knows.

## Considered Options

- **`middleware.SetCaller(ctx, id)`, one named field.** Narrower, and it would fix the field's name across services. Rejected: the case that prompted this also needs the token's id on the line, and the next will need something else. One library that sets the caller (nidhogg's client) fixes the name as well as mjolnir could.
- **Run authentication above the logger.** The logger would then see the derived context. Rejected: the framework stack is fixed and app middleware runs inside it by design, so that a request app middleware rejects is still logged.
- **Have the application write its own line.** What nidhogg's client did. Rejected: two lines per request, joined by request id, for what is one fact about one request.
- **A mutable `*slog.Logger` on the context that inner code replaces.** Lets inner code change anything about the line, including dropping the framework's own fields. Rejected as far more power than adding fields needs.

## Consequences

- An application can write anything to the access line, including values it should not log. The package does not redact (ADR-0004), and this adds a way to need to.
- An annotation made after the handler returns, from a goroutine that outlives the request, may miss the access line. It is not an error.
- Each request pays for a holder, a context value and a copy of the request to carry it, whether or not anything annotates it.
