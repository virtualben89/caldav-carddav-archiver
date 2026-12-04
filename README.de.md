# caldav-carddav-archiver

Ein **One-Way-Archiv für CalDAV/CardDAV**: Es holt regelmäßig Kalender, Aufgaben und Kontakte von deinen DAV-Servern und bewahrt jede Version jedes Eintrags auf, sodass nichts verloren geht. Angelehnt an [mail-archiver](https://github.com/s1t5/mail-archiver). English version: [README.md](README.md).

- Ein statisches Go-Binary, serverseitig gerenderte Oberfläche (html/template + htmx, mitgeliefert, kein CDN), PostgreSQL, Docker.
- Oberfläche auf Englisch und Deutsch.
- Lizenz: AGPL-3.0-only.

## Status

**Frühe Entwicklung, Meilenstein M0 (Gerüst).** Der Server startet nur, liefert eine Startseite, `/healthz` und `/readyz`. Archivfunktionen gibt es noch nicht. Nicht für echte Daten verwenden.

## Roadmap

| Meilenstein | Inhalt |
|---|---|
| M0 | Repo-Gerüst, CI, Docker-Image, compose, Release-Automatisierung (0.1.0) |
| M1 | DB-Schema + Migrationen, DAV-Client, Sync-Engine mit Versionierung |
| M2 | Web-UI: Login + TOTP, Benutzer/Rollen, Accounts, Dashboard, Eintrags-Browser, i18n |
| M3 | Volltextsuche + Export (.ics/.vcf, ZIP, Stand zu Zeitpunkt X) |
| M4 | Provider Mailcow + Stalwart, Import-Assistent, Service-Account-Modus |
| M5 | Scheduler-Feinschliff, Benachrichtigungen, Prometheus-Metriken, Aufbewahrung, Audit-Log-UI |
| M6 | Restore (nur Admin, in neue Collection, überschreibt nie) |
| M7 | Hardening, Doku, Security-Review, 1.0.0 |

Details: [docs/architecture.md](docs/architecture.md) (englisch).

## Schnellstart

```sh
git clone https://github.com/virtualben89/caldav-carddav-archiver && cd caldav-carddav-archiver
umask 077
openssl rand -hex 24 > secrets/db_password
printf 'postgres://archiver:%s@db:5432/archiver?sslmode=disable' "$(cat secrets/db_password)" > secrets/database_url
openssl rand -base64 32 > secrets/master_key
cp .env.example .env
docker compose up -d --build
curl http://127.0.0.1:8080/healthz
```

Die App lauscht nur auf `127.0.0.1:8080`; davor gehört ein Reverse Proxy (siehe `compose.traefik.example.yaml`). Die Datenbank liegt in einem internen Netz und wird nicht veröffentlicht.

## Konfiguration

Jede Variable kann auch als `<NAME>_FILE` angegeben werden (Pfad zu einer Datei mit dem Wert, z. B. Docker-Secret). Beides gleichzeitig ist ein Fehler.

| Variable | Standard | Beschreibung |
|---|---|---|
| `ARCHIVER_LISTEN_ADDR` | `:8080` | Lauschadresse |
| `ARCHIVER_DATABASE_URL` | – | PostgreSQL-URL (geheim). `/readyz` prüft bei gesetzter URL die Erreichbarkeit der DB |
| `ARCHIVER_MASTER_KEY` | – | Base64 von 32 Bytes, verschlüsselt gespeicherte Zugangsdaten (geheim). Wird bei Angabe validiert |
| `ARCHIVER_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `ARCHIVER_TRUSTED_PROXIES` | – | Kommagetrennte CIDRs, deren `X-Forwarded-*`-Header vertraut wird |
| `ARCHIVER_BASE_URL` | – | Öffentliche URL, z. B. `https://archive.example.com` |

## Sicherheitshinweise

- Distroless-nonroot-Image, schreibgeschütztes Root-Dateisystem, alle Capabilities entfernt, `no-new-privileges`.
- Strikte CSP ohne Inline-Script/-Style, keine Drittanbieter-Assets; HSTS nur hinter TLS.
- Geheimnisse nur per Umgebung oder `_FILE`, nie im Log.
- Schwachstellen bitte privat melden: siehe [SECURITY.md](SECURITY.md).

## Entwicklung

Siehe [CONTRIBUTING.md](CONTRIBUTING.md) (englisch). Kurz: `make test lint build`.

## Lizenz

[AGPL-3.0-only](LICENSE). Das mitgelieferte htmx steht unter 0BSD (`internal/web/static/htmx.LICENSE`).
