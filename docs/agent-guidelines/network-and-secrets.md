# Network And Secrets

The dev environment requires proxy for external sites but direct access for
Scion and domestic cloud mirrors.

## Proxy Rules

- GitHub, PyPI, and other external sites: run `source ~/.myshrc` first to enable
  proxy.
- Scion at `scion.opencsg.com`, Aliyun OSS, and other domestic sites: use direct
  connection. If proxy was previously enabled, run `unset https_proxy` before
  accessing.

## Git Push Workflow

GitHub (`origin`) `main` is the source of truth. Pushing `main` to GitHub
triggers `.github/workflows/sync-scion.yml`, which uses the `scion-sync`
environment to update Scion (`OpenCSG-Community/csglite`) `main`. Release tags
and release assets sync through `.github/workflows/release.yml`.

When the user asks to push or says "commit and push":

1. Push to GitHub only, with proxy: `source ~/.myshrc && git push origin main`.
2. Do not push directly to Scion unless the user explicitly requests it or the
   GitHub sync workflow cannot be used.

Do not push `v*` release tags to Scion manually; the Release workflow handles
that.

## Download And Upload Workflow

- Downloading from GitHub releases: `source ~/.myshrc` before `curl` or `wget`.
- Uploading to Scion or Aliyun OSS: `unset https_proxy`, then run the upload
  command.

## Scion And OSS Credentials

- When a task requires Scion API or Aliyun OSS authentication, always load
  credentials from `local/secrets.env` (`SCION_TOKEN`, `STARHUB_OSS_*`).
- Never hardcode, paste, or commit tokens or secrets in commands, code, docs,
  commit messages, or chat output.
- Keep `local/secrets.env` local-only; it is gitignored.
- `scripts/push.sh` auto-sources `local/secrets.env` when `SCION_TOKEN` is
  unset.
- Automated Scion sync for `main` and tag releases loads `SCION_TOKEN` from the
  GitHub Actions `scion-sync` environment. Configure it as an environment secret
  with write and release permissions on `OpenCSG-Community/csglite`; never add
  the token to repository files or workflow literals.

```sh
if [ -z "${SCION_TOKEN:-}" ] && [ -f "./local/secrets.env" ]; then
  . "./local/secrets.env"
fi
```
