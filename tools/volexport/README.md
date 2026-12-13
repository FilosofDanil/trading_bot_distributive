# volexport

Temporary read-only file server for copying state files off an old Railway volume over the private network. Never writes, deletes or modifies anything. Remove after migration.

Env: `CONTROL_TOKEN` (required, otherwise 503), `DATA_DIR` (default `/data`), `PORT` (default `8080`).

Endpoints:
- `GET /healthz` - 200 `ok`, no auth.
- `GET /files` - JSON list of `{name,size,sha256,mtime}`; header `X-Control-Token` required.
- `GET /file?name=<rel>` - streams the file with `X-Sha256`; same auth.

Build context is this directory: `docker build -t volexport .`
