# github.com/brutella/hap v0.0.35, patched

Copy of brutella/hap v0.0.35 (MIT, see LICENSE) with `cmd/`, `gen/`, `_img/`,
the Taskfile and the tests removed, and four changes:

- `session.go`, `server.go`: the session keeps the pair-verify shared secret
  and `(*Server).SharedKey(*http.Request)` returns it. HomeKit Secure Video's
  HomeKit Data Stream derives its encryption keys from that secret, and
  upstream keeps it private.
- `characteristics.go`: a plain (not timed) write to a characteristic with
  the timed write permission dereferenced the missing timed write and
  panicked; it is now let through, as HAP-NodeJS does.
- `characteristic/c.go`: a write equal to the current value skipped the
  write handler, so a write-response characteristic written the same request
  twice (HKSV3's WebRTC offer, say) got no answer; such writes now always
  reach the handler.
- `pairings.go`: List Pairings has no identifier, which the decoder required,
  so every list from a home hub was refused with 400 ("tlv8: EOF"); and the
  list answer now starts with state M2 and separates the pairings, as HAP
  5.12 asks (`pairings_list_test.go`).

Used through the `replace` in go.mod. Drop it if upstream grows an accessor.
