# logging

The structured logging interface of the devshard module. Callers pass the subsystem as a key-value pair. An embedder installs its own logger; one that routes to the default `slog` handler with fixed prefix attributes is provided. Context-aware variants forward the request context so a handler can stamp trace and request identifiers, and a logger without context support still receives every line.

## Stage lines and request identifiers

A request identifier is attached to the context once and preserved afterwards unless explicitly replaced. A stage line carries the request identifier and the stage name. In JSON mode it is emitted as structured attributes, with numbers and booleans kept typed; in text mode it is a `key=value` line written with the standard `log` package, which bypasses the installed logger.
