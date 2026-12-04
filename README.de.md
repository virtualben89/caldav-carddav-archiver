# caldav-carddav-archiver

Ein **One-Way-Archiv für CalDAV/CardDAV**: Es holt regelmäßig Kalender, Aufgaben und Kontakte von deinen DAV-Servern und bewahrt jede Version jedes Eintrags auf, sodass nichts verloren geht. Angelehnt an [mail-archiver](https://github.com/s1t5/mail-archiver). English version: [README.md](README.md).

- Ein statisches Go-Binary, serverseitig gerenderte Oberfläche (html/template + htmx, mitgeliefert, kein CDN), PostgreSQL, Docker.
- Oberfläche auf Englisch und Deutsch.
- Lizenz: AGPL-3.0-only.

## Status

**Frühe Entwicklung, Meilenstein M1 (Sync-Engine, noch keine Web-Oberfläche).** Funktioniert: PostgreSQL-Schema + Migrationen, verschlüsselte Zugangsdaten, CalDAV/CardDAV-Discovery und inkrementeller Sync (Termine, Aufgaben, Kontakte) mit voller Versionierung und Löschmarkierung, Scheduler in `serve` sowie CLI-Befehle für Server, Accounts und Sync. Archivinhalte lassen sich bisher nur in der Datenbank ansehen. Noch nicht für Produktivdaten geeignet.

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

Die App lauscht nur auf `127.0.0.1:8080`; davor gehört ein Reverse Proxy (siehe `compose.traefik.example.yaml`). Die Datenbank liegt in einem internen Netz und wird nicht veröffentlicht. Migrationen laufen beim Start automatisch.

### Account archivieren (CLI)

```sh
arch() { docker compose exec -T app /archiver "$@"; }
arch server add --kind stalwart --name mail --url https://mail.example.com
# Passwort / App-Passwort kommt über stdin, nie als Flag:
printf '%s\n' 'app-passwort' | arch account add --server 1 --email alice@example.com
arch account test 1          # nur Discovery: zeigt die Collections, die archiviert werden
arch sync --account 1        # sofort synchronisieren, gibt eine Zusammenfassung aus
arch account list
```

Stalwart-Service-Account-Modus: `--auth-mode service_account --username 'alice@example.com%archiver@example.com'` mit dem Passwort des Kontos `archiver` (braucht die Berechtigung `impersonate`). Der Scheduler in `serve` synchronisiert jeden aktiven Account alle `ARCHIVER_SYNC_INTERVAL` (pro Account mit `--interval` überschreibbar). Weitere Befehle: `account enable|disable ID`, `server list`, `sync --all`, `migrate`, `rotate-key`; `archiver <befehl> --help` zeigt die Flags.

Schlüsselwechsel: neuen Schlüssel als `ARCHIVER_MASTER_KEY`, alten als `ARCHIVER_MASTER_KEY_OLD` setzen, `archiver rotate-key` ausführen, danach den alten Schlüssel entfernen.

## Konfiguration

Jede Variable kann auch als `<NAME>_FILE` angegeben werden (Pfad zu einer Datei mit dem Wert, z. B. Docker-Secret). Beides gleichzeitig ist ein Fehler.

| Variable | Standard | Beschreibung |
|---|---|---|
| `ARCHIVER_LISTEN_ADDR` | `:8080` | Lauschadresse |
| `ARCHIVER_DATABASE_URL` | – | PostgreSQL-URL (geheim). Für alles außer der Startseite nötig; `/readyz` pingt die DB |
| `ARCHIVER_MASTER_KEY` | – | Base64 von 32 Bytes, verschlüsselt gespeicherte Zugangsdaten (geheim). Nötig für Sync und neue Accounts |
| `ARCHIVER_MASTER_KEY_OLD` | – | Vorheriger Master-Key, nur für `rotate-key` (geheim) |
| `ARCHIVER_SYNC_INTERVAL` | `1h` | Standardabstand zwischen Syncs eines Accounts (Go-Duration, ≥ 1m) |
| `ARCHIVER_FULL_RESYNC_INTERVAL` | `24h` | Wie oft jede Collection komplett neu aufgelistet wird, um Löschungen zu finden, die der Sync-Token des Servers übersieht (Go-Duration, `0` deaktiviert) |
| `ARCHIVER_SYNC_CONCURRENCY` | `4` | Parallel synchronisierte Accounts im Scheduler |
| `ARCHIVER_DELETE_GUARD_PERCENT` | `50` | Sicherheitssperre: nie mehr als diesen Anteil (%) einer Collection in einem Sync als gelöscht markieren … |
| `ARCHIVER_DELETE_GUARD_MIN` | `10` | … wenn das zugleich mehr als so viele Einträge sind |
| `ARCHIVER_DAV_MAX_RESPONSE_MIB` | `50` | Maximale Größe einer DAV-Antwort |
| `ARCHIVER_DAV_MAX_RESOURCE_MIB` | `10` | Maximale Größe eines Termins/einer Aufgabe/eines Kontakts |
| `ARCHIVER_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `ARCHIVER_TRUSTED_PROXIES` | – | Kommagetrennte CIDRs, deren `X-Forwarded-*`-Header vertraut wird |
| `ARCHIVER_BASE_URL` | – | Öffentliche URL, z. B. `https://archive.example.com` |

## Sicherheitshinweise

- Distroless-nonroot-Image, schreibgeschütztes Root-Dateisystem, alle Capabilities entfernt, `no-new-privileges`.
- Strikte CSP ohne Inline-Script/-Style, keine Drittanbieter-Assets; HSTS nur hinter TLS.
- Geheimnisse nur per Umgebung oder `_FILE`, nie im Log. DAV-Zugangsdaten werden AES-256-GCM-verschlüsselt gespeichert.
- Der DAV-Client spricht nur mit dem konfigurierten Server (keine Redirects auf andere Hosts), prüft TLS standardmäßig und begrenzt Antwortgrößen und XML-Tiefe.
- Archivsicherheit: Es wird nie etwas endgültig gelöscht; Massenlöschungen und verschwundene Collections hält eine Sperre zurück (siehe [docs/architecture.md](docs/architecture.md)).
- Schwachstellen bitte privat melden: siehe [SECURITY.md](SECURITY.md).

## Entwicklung

Siehe [CONTRIBUTING.md](CONTRIBUTING.md) (englisch). Kurz: `make test lint build`. Integrationstests (Postgres + Stalwart): `make test-integration`, siehe [CLAUDE.md](CLAUDE.md).

## Lizenz

[AGPL-3.0-only](LICENSE). Das mitgelieferte htmx steht unter 0BSD (`internal/web/static/htmx.LICENSE`).
