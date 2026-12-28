# mrai-me repository backups

GitHub Actions workflow that mirrors public and private repositories owned by
`mrai-me` into Cloudflare R2 as incremental git bundles.

## How it works

- Public repositories are discovered from the GitHub public API.
- Private repositories are supplied through the encrypted
  `BACKUP_PRIVATE_REPOS` secret as a JSON array:

  ```json
  [
    {
      "name": "repo-name",
      "fork": false,
      "deploy_key": "-----BEGIN OPENSSH PRIVATE KEY-----\n...\n-----END OPENSSH PRIVATE KEY-----\n"
    }
  ]
  ```

  Each private repository uses a read-only SSH deploy key. The workflow never
  commits credentials; R2 credentials and deploy keys live only in GitHub
  Actions secrets.
- Every run checks whether a repository changed. Unchanged repositories are
  skipped without cloning. Changed repositories are cloned as a mirror, then
  only new git objects are uploaded as an incremental bundle.
- Bundles are compacted into a fresh full bundle after a size-dependent number
  of increments. Old bundles are deleted after the new state is safely stored.
- Repository names are masked as `<owner>/******` in logs, including error
  messages, so public Actions logs do not reveal repository names.

## Backup cadence

The scheduled workflow runs every 6 hours. Size is the repository size reported
by GitHub (or measured mirror size for private repositories).

| Repository size | Minimum interval | Compaction after |
| --- | --- | --- |
| up to 10 MB | every run (6h) | 30 increments |
| up to 100 MB | about 1 day | 14 increments |
| up to 500 MB | about 3 days | 6 increments |
| over 500 MB | about 1 week | 4 increments |

Forked repositories are included by default. Each repository is stored under
`repos/<owner>/<repo>/bundles/` and its metadata in `state/<owner>/<repo>.json`.

## Manual run

The workflow supports `workflow_dispatch` inputs:

- `visibility`: `all` (default), `public`, or `private`
- `include_forks`: default `true`
- `force`: ignore the size schedule and unchanged checks, write a fresh full
  bundle, and replace the previous chain
- `repos`: optional comma-separated repository names

## Secrets

Configure these repository Actions secrets:

- `R2_ACCOUNT_ID`
- `R2_BUCKET`
- `R2_ACCESS_KEY_ID`
- `R2_SECRET_ACCESS_KEY`
- `BACKUP_PRIVATE_REPOS`

The R2 API token is scoped to the single backup bucket with object read/write
permissions only.

## Restore

Restore a repository from R2 into an empty directory with the same R2 secrets
available in the environment:

```sh
go run ./backup restore <owner>/<repo> ./restored-repo
```

The command downloads the base bundle and its incremental bundles, applies
them in order, then sets refs and `HEAD` to the exact backed-up snapshot.
