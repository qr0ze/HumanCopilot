# Human Copilot

- Read `docs/SAFETY.md` before touching the request lifecycle. Preserve explicit human responses and handle cancellations and stale requests.
- `doctrine-on.md` and `doctrine-off.md` are inputs to the integration. Keep them separate from project instructions.
- Use an isolated home. Run the relevant test under `tests/`, `python3 tests/drive_tui.py` for terminal behavior or `gjs -m tests/drive_overlay.js` for shell-independent logic.
- The overlay driver does not load GNOME Shell. Check the extension syntax separately as in `selftest.py`. Avoid modifying a real agent installation.
- For `client/` run `go vet ./... && go test ./...` there. Use the standard library only. `docs/transports.md` is the wire contract. Change it, the client and every receiver together.
