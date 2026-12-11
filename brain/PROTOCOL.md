# Brain protocol v1

The Python brain is a stateless helper of the Go engine: it parses documents, chunks text, embeds text with a local model, suggests memory operations and scores retrieval. It has no database, no network and no secrets. The Go side is `internal/brainclient`; `brain/tests/contract.json` holds example requests and responses that both sides test against.

## Transport and authentication

- HTTP/1.1 with JSON over one Unix stream socket. Every request is `POST` with `Content-Type: application/json`, UTF-8, exactly one `Content-Length` and no `Transfer-Encoding`.
- The socket lives in a directory that is owned by the engine user with mode 0700; the socket itself is 0600. The brain refuses to start otherwise, and the Go client re-checks the directory and socket modes at every dial.
- The 32-byte brain key is inherited on a descriptor: `--key-fd N`. The brain reads it (looping over short reads) and fails closed on any other length. There is no systemd socket activation and the key is never in the environment, on the command line or in a file.
- Every request carries `Authorization: Bearer v1.<unix-seconds>.<tenant>.<nonce>.<sha256(body)>.<signature>`. The signature is HMAC-SHA256 of `POST\n<route>\n<claims>` under the key, where claims is the token without the signature. The token binds method, route, tenant, the SHA-256 of the exact body, a 60 second window (5 seconds of clock skew allowed) and a single-use nonce (at most 4096 live nonces; fail closed when full). The token is verified before the body is read.
- The body must be a JSON object without duplicate keys. `allowed_root` must be absent or empty (the brain never opens a path the engine names; files travel as bytes) and a `tenant` field, when present, must equal the token's tenant. Anything else is 403.
- Limits: 10 MiB for raw files, Markdown and the combined text of chunks or embedding inputs (`MaxBytes`); the wire limit is 6 x 10 MiB + 2 MiB for JSON escaping and base64.

## Status codes

| Status | Meaning | Go error | Retry |
|---|---|---|---|
| 200 | Result | | |
| 400 | Invalid request, or a document that cannot be parsed (corrupt or truncated ZIP, malformed PDF, invalid CSV, ...) | `ErrBadRequest` | no |
| 401 | Missing, malformed, expired, replayed or foreign token, or a body that does not match its token | `ErrUnauthorized` | no |
| 403 | Foreign tenant or a filesystem root | `ErrForbidden` | no |
| 404 | Unknown route | | no |
| 413 | Payload or response over the limit | `ErrTooLarge` | no |
| 503 | The sandbox (bubblewrap), the embedding server or the engine callback is unavailable. Non-200 and over-wire-limit callback replies return a generic error. | `ErrUnavailable` (`Retryable`) | yes |

Errors carry `{"error": "<short reason>"}` and never any document text. Bad user files are always 400; 503 means infrastructure.

## Routes

- `/v1/parse` `{path, data, mime}`: `data` is the file, base64 encoded; `path` is a bare file name (no separators). The type is chosen by extension (`mime` is advisory): txt, md, markdown, csv, json, html, htm, docx, xlsx, pptx and pdf. Returns `{title, markdown}`. Parsing runs in a bubblewrap sandbox (see below) and fails closed (503) without it. PDF text comes from `pypdf`; encrypted PDFs and PDFs over 2000 pages are refused; without the package the route answers 400 `parser dependency not installed`.
- `/v1/chunk` `{markdown, strategy, max_tokens}`: strategy `heading` or `paragraph`, `max_tokens` 1 to 2048 (budget of two UTF-8 bytes per nominal token, cuts never lose bytes or split a character). Returns `{chunks: [{ordinal, text, meta}]}`.
- `/v1/embed` `{model, query, texts}`: 1 to 32 texts. Models are `embeddinggemma-2` and `nomic-v2-moe` (also accepted as `local/<name>`). Returns `{model, dim, vectors}` with L2-normalized vectors. Prefixes are those of ADR 0003 (gemma: `task: question answering | query: ` and `title: <first line> | text: <rest>`; nomic: `search_query: ` and `search_document: `), so stored vectors stay valid. The nomic input is limited to 480 UTF-8 bytes before its prefix. Hosted embeddings (Gemini) do not go through the brain; the engine calls its gateway.
- `/v1/extract` `{messages, existing, callback_token}`: returns `{ops, episode}`. Parts need a trust label of `customer`, `staff`, `owner` or `system`; an `untrusted` or unknown label rejects the request. Operations are suggestions: every operation is validated on its own, `target_id` must be one of the offered ones, and scope, owner and provenance are overwritten by the engine.
- `/v1/setup` `{markdown, max_tokens, callback_token}`: two model callbacks (chunking choice, then test cases). Returns `{strategy, chunks, cases}` where a case is `{question, expected_ordinal}` and `-1` means the question must be rejected. The model sees at most 40000 characters, so large documents are sampled.
- `/v1/eval` `{cases, results, min_recall?, min_rejection?}`: `results[i]` is the list of ordinals retrieved for `cases[i]` (null or empty means rejected). Returns `{recall, rejection, passed, status}`; defaults are 0.8 and 1.0; `status` is `ready` or `draft`.
- `/v1/chat-import` `{path, data, cursor?, max_lines?}`: one page of a WhatsApp export (`.txt`). Returns `{sha256, cursor, total_lines, messages}`. The cursor is `{sha256, line}` and is bound to the digest of the exact bytes; a changed file invalidates it. `max_lines` is 1 to 3000 (default 300). The engine stores a cursor only after applying the page.

## Parser sandbox

Parsing runs in a child process under bubblewrap: `--unshare-all` (network, PID, IPC, UTS, user), `--clearenv`, `--die-with-parent`, `--new-session`, no home, no working tree, no temporary directory. Only the Python interpreter, its standard library, system libraries, the five worker files and (for PDF) the `pypdf` package directory are mounted, read-only. Python runs with `-S -B`; the worker sets `RLIMIT_AS` 384 MiB, CPU 15 s and an output size limit, and the parent kills it after 20 s. Any failure of the worker on a document is a 400; failing to start or finishing abnormally (timeout, killed) is a 503.

## Local embedding server

`llama-server` is started on demand by the first embed request, on a private Unix socket in a temporary directory under the socket directory, through `llama_exec.py`: seccomp allows only `AF_UNIX` sockets, `NO_NEW_PRIVS`, `umask 0177`. The model file is opened once, its SHA-256 is verified on that descriptor and the same descriptor is passed to the server (no check/use gap). Paths come from the environment: `WHOSQU_LLAMA_SERVER`, `WHOSQU_EMBEDDINGGEMMA_MODEL` and `WHOSQU_NOMIC_MODEL` (absolute paths; digests are pinned in `embed.py` and `docs/dependencies.md`).

### Idle shutdown and supervision

- `--idle-timeout SECONDS` (default 300, `0` disables): after that long without a request in flight the brain stops its `llama-server` child. The brain itself keeps running and the next embed request starts a new child (cold start up to about 45 s, so the engine bounds query embedding with its own timeout and falls back to keyword search).
- On SIGTERM or normal exit the brain stops the child and removes the socket. After SIGKILL or an out-of-memory kill the socket file is left behind: at the next start the brain removes a socket that nobody listens on (and that is owned by the same user), and refuses to start if another brain answers on it or if the path is any other kind of file. A supervisor therefore only needs to restart the process.

## Engine callbacks

`WHOSQU_ENGINE_SOCKET` is the absolute path of the engine's callback socket (private directory, mode 0600). The brain POSTs `/v1/generate` with `{call_token, system, input}` and expects 200 `{text}`. The engine resolves the token to the identity of the original request, authorizes it, applies the budget, audits and calls its gateway; identities in request data are never trusted. A grant allows a fixed number of callbacks (1 for extract, 2 for setup), expires after 2 minutes per allowed callback and is revoked when the request that carried it returns. A non-200 callback reply or a reply over the wire limit yields 503 with `brain backend unavailable`; the callback body is never returned. Malformed JSON also fails the operation. The input of a callback is limited to 512 KiB by the engine (the brain re-encodes JSON with escapes, so accent-heavy text can approach that limit sooner).
