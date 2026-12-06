# Operator secrets

Operator secrets are provider keys that belong to the operator, not to a tenant (for example the Gemini key behind `OPERATOR_GEMINI`). Only built-in provider calls can read them.

## Vault (preferred)

The value comes from stdin only: never from argv, and the terminal does not echo it. It needs `WHOSQU_MASTER_KEY_FILE`.

```
whosqu --home HOME secret set-operator OPERATOR_GEMINI     # type or pipe the value
whosqu --home HOME secret list-operator                    # names only, never values
```

## Optional env file (`WHOSQU_ENV_FILE`)

Set `WHOSQU_ENV_FILE=/path/to/file` for `run`, `ask` and `fleet` to use a simple `KEY=VALUE` file as a read-only fallback when the vault has no such reference.

- The file must be a regular file (no symlink), owned by the current user, mode 0600. Anything else makes startup fail; the error never quotes the file.
- Only an allowlist is read, as in the legacy engine: `GEMINI_API_KEY` (first) and `GOOGLE_API_KEY` both stand in for `OPERATOR_GEMINI`. Every other line is ignored.
- Lookup order for a built-in provider: tenant vault, operator vault, env file.
- The values are kept in memory only. They are never written to the vault, never exported into the process environment, and so never reach MCP helpers, the brain or bwrap children. They are registered with the redactor.
- It needs the master key, because the fallback lives in the vault resolver.

Legacy parity: the old engine read `$WHOSQU_ENV_FILE` (else `~/.config/whosqu/gateway.env`) and the keys `GEMINI_API_KEY` or `GOOGLE_API_KEY`. The v1 engine does not search the default paths.

## Migration note

`migrate v1 --replace-provider OLD=gemini` also rewrites a legacy `embeddings` setting to `gemini/gemini-embedding-2` with dim 768 (the size the legacy engine used) and reports it, so chat embeddings are not left off for lack of a dimension.
