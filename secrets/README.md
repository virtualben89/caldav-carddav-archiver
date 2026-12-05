# secrets/

Docker secret files used by `compose.yaml`. Everything here except this file is gitignored.

```sh
umask 077
openssl rand -hex 24 > secrets/db_password
printf 'postgres://archiver:%s@db:5432/archiver?sslmode=disable' "$(cat secrets/db_password)" > secrets/database_url
openssl rand -base64 32 > secrets/master_key
```

Optional, for `ARCHIVER_METRICS=on` on the main port: `openssl rand -hex 24 > secrets/metrics_token` and add it as a secret (`ARCHIVER_METRICS_TOKEN_FILE`).

Back up `master_key`: without it stored credentials cannot be decrypted.
