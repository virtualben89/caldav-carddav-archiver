# caldav-carddav-archiver

Ein **One-Way-Archiv für CalDAV/CardDAV**: Es holt regelmäßig Kalender, Aufgaben und Kontakte von deinen DAV-Servern und bewahrt jede Version jedes Eintrags auf, sodass nichts verloren geht. Angelehnt an [mail-archiver](https://github.com/s1t5/mail-archiver). English version: [README.md](README.md).

- Ein statisches Go-Binary, serverseitig gerenderte Oberfläche (html/template + htmx, mitgeliefert, kein CDN), PostgreSQL, Docker.
- Oberfläche auf Englisch und Deutsch.
- Lizenz: AGPL-3.0-only.

| Dashboard | Suche mit Datumsfilter (Serientermine) |
|---|---|
| ![Dashboard](docs/images/dashboard-de.png) | ![Datumsfilter](docs/images/archive-date-filter-recurring-de.png) |
| **Wiederherstellung in neue Kalender** | **Dunkler Modus** |
| ![Wiederherstellung mit eigenem Aufgabenkalender](docs/images/restore-split-tasks-de.png) | ![Konto im dunklen Modus](docs/images/archive-account-en-dark.png) |

## Funktionen

- **Archiv**: CalDAV/CardDAV-Discovery und inkrementeller Sync (RFC 6578 sync-collection, CTag/ETag-Fallback, tägliche Vollabgleiche) von Terminen, Aufgaben und Kontakten; jede Änderung wird eine neue Version (SHA-256), Löschungen werden nur markiert, ein Sicherheitsmechanismus hält Massenlöschungen zurück, bis ein Admin entscheidet.
- **Provider**: Import-Assistent für Mailcow und Stalwart (Verwaltungs-API, App-Passwörter pro Benutzer oder ein Stalwart-Dienstkonto), „Neue Konten suchen“, „Entfernte Konten prüfen“.
- **Durchsuchen und Suche**: Archiv-Browser mit Versionsverlauf, Diff, Rohansicht und Download; Volltextsuche mit Akzent-Faltung, Präfix, Phrasen, ODER/Ausschluss, fehlertolerantem Fallback, Filtern für Konto, Sammlung, Typ und **Zeitraum – Serientermine treffen bei jedem Vorkommen** (RRULE, RDATE, EXDATE, verschobene Termine; Outlook/Exchange-Windows-Zeitzonen und eigene VTIMEZONEs).
- **Export**: ZIP pro Konto oder Sammlung, auch **im Stand eines beliebigen Zeitpunkts**, mit Manifest und Prüfsummen (Web und CLI).
- **Wiederherstellung** (Admins): eine Sammlung zu einem Zeitpunkt, ausgewählte Einträge oder eine Version, immer in eine **neue** Sammlung, nur bedingte Schreibzugriffe (überschreibt und löscht nie), Einladungen unterdrückt, fortsetzbare Aufträge; Server, die nur einen Komponententyp pro Kalender erlauben, bekommen die Aufgaben in einem zweiten neuen Kalender.
- **Benutzer**: lokale Konten, Argon2id, TOTP (Pflicht für Admins) mit Wiederherstellungscodes, Benutzer sehen nur die ihnen zugewiesenen Archiv-Konten; jede Änderung wird protokolliert (Audit-Log mit CSV-Export).
- **Betrieb**: Scheduler mit Slots pro Konto und Backoff, Benachrichtigungen (E-Mail, Gotify, ntfy, signierte Webhooks), Prometheus-Metriken (dauerhafte Zähler), Aufbewahrung pro Konto mit Probelauf, DSGVO-Löschung, Zustandsübersicht im Dashboard.
- **Sicherheit**: strikte CSP, CSRF-Tokens + Origin-Prüfung, Login-Drosselung in der Datenbank (gilt für alle Replikate), mit AES-256-GCM verschlüsselte Zugangsdaten mit Schlüsselwechsel, schreibgeschützter Container ohne root, signierte Images mit SBOM. Siehe [docs/security-review.md](docs/security-review.md) (englisch).

## Status

**0.8 – Funktionsumfang für 1.0 komplett, gehärtet (Meilenstein M7).** Alle Meilensteine M0–M7 sind umgesetzt und gegen Stalwart (Integrations- und E2E-Tests) sowie einen Mailcow-API-Mock getestet. 1.0.0 folgt nach einem Test mit einer echten Mailcow/SOGo-Installation. Bis dahin: neben deinen bestehenden Backups betreiben, nicht statt ihrer.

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
| M7 | Härtung, Security-Review, Performance, Doku (0.8.0); 1.0.0 nach dem Test mit echter Mailcow |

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

### Erster Admin

Der erste Administrator lässt sich nur auf der Kommandozeile anlegen; das Passwort kommt über stdin oder eine verdeckte Eingabe, nie als Flag:

```sh
docker compose exec app /archiver user create-admin --username admin --email admin@example.com
```

Danach in der Web-Oberfläche anmelden. Admins müssen direkt nach dem ersten Passwort-Login TOTP (Authenticator-App) einrichten; zehn Einmal-Wiederherstellungscodes werden einmalig angezeigt. Weitere Benutzer werden in der Oberfläche angelegt (Benutzer): Admins sehen alles, Benutzer nur die ihnen zugewiesenen Archiv-Accounts (nur lesend). Eine globale Einstellung kann 2FA für alle Benutzer vorschreiben.

Notfallzugang per CLI (alles im Audit-Log): `user list`, `user reset-password --username U`, `user reset-2fa --username U`, `user disable|enable --username U` (`enable` hebt auch eine Login-Sperre auf).

### Konten aus Mailcow oder Stalwart importieren

1. Server → Server hinzufügen (Typ Stalwart oder Mailcow, Basis-URL). Auf der Serverseite den **API-Schlüssel** hinterlegen (nur schreibbar): Stalwart: API-Schlüssel eines Kontos, das auf `authenticate`, `sysAccountQuery`, `sysAccountGet` beschränkt ist; Mailcow: ein **schreibgeschützter** API-Schlüssel, die IP dieses Hosts in der Freigabeliste. „API testen“ zeigt, wie viele Konten der Schlüssel auflisten kann.
2. Nur Stalwart, optional: ein **Dienstkonto** (Login + Passwort eines Kontos nur mit `authenticate` und `impersonate`), dann sind keine Passwörter pro Benutzer nötig.
3. Konten → Konten importieren: Server wählen, Konten filtern/auswählen (bereits archivierte sind markiert), Dienstkonto oder App-Passwörter wählen (ein Feld pro Konto; leer = übersprungen), optional Intervall und Benutzer mit Zugriff.
4. Der Assistent legt die Konten an, testet jede DAV-Verbindung und zeigt das Ergebnis (fehlgeschlagene werden deaktiviert angelegt, sofern nicht abgewählt), danach „Angelegte Konten jetzt synchronisieren“.

Mailcow bietet keinen unterstützten Dienstkonto-Modus für DAV; pro Postfach ein App-Passwort nur mit dem Protokoll „DAV“ anlegen. Einrichtung, minimale Rechte und Bedrohungshinweise: [docs/providers.de.md](docs/providers.de.md). Die Serverseite bietet außerdem „Neue Konten entdecken“ und „Auf entfernte Konten prüfen“ (nur informativ, es wird nichts gelöscht).

Per CLI (alles im Audit-Log; Geheimnisse nur über stdin):

```sh
printf '%s\n' "$API_KEY" | arch server set-api-key --id 1
printf '%s\n' "$SVC_PW"  | arch server set-service-account --id 1 --username archiver@example.com
arch provider list-accounts --server 1 [--json]
arch provider import --server 1 --all-new --auth-mode service_account
printf 'alice@example.com\t%s\n' "$APP_PW" | arch provider import --server 2 --email alice@example.com --auth-mode app_password
```

### Account manuell archivieren

In der Web-Oberfläche: Server → Server hinzufügen, dann Konten → Konto hinzufügen (das DAV-Passwort wird verschlüsselt gespeichert und kann nur ersetzt, nie angezeigt werden), „Verbindung testen“, „Jetzt synchronisieren“. Dasselbe geht per CLI:

```sh
arch() { docker compose exec -T app /archiver "$@"; }
arch server add --kind stalwart --name mail --url https://mail.example.com
# Passwort / App-Passwort kommt über stdin, nie als Flag:
printf '%s\n' 'app-passwort' | arch account add --server 1 --email alice@example.com
arch account test 1          # nur Discovery: zeigt die Collections, die archiviert werden
arch sync --account 1        # sofort synchronisieren, gibt eine Zusammenfassung aus
arch account list
```

Stalwart-Service-Account-Modus: Ist am Server ein Dienstkonto hinterlegt, nutzt `account add --use-service-account` dieses (der Login `alice@example.com%archiver@example.com` wird automatisch gebildet); die ältere Form pro Account `--username 'alice@example.com%archiver@example.com'` mit dem Passwort von `archiver` funktioniert weiterhin. Der Scheduler in `serve` synchronisiert jeden aktiven Account alle `ARCHIVER_SYNC_INTERVAL` (pro Account mit `--interval` überschreibbar). Weitere Befehle: `account enable|disable ID`, `server list`, `sync --all`, `migrate`, `rotate-key`; `archiver <befehl> --help` zeigt die Flags.

### Suche

Die Suche (obere Navigation) durchsucht Titel, Beschreibung, Ort, Organisator, Teilnehmer, Name, E-Mails, Telefonnummern, Organisation und Kategorien. Groß-/Kleinschreibung und Akzente werden ignoriert (`Renee` findet `Renée`).

| Eingabe | Bedeutung |
|---|---|
| `team besprech` | alle Wörter; das letzte auch als Wortanfang (findet „Besprechung“) |
| `"budget review"` | genaue Phrase |
| `budget OR review` | eines der Wörter |
| `budget -review` | ohne „review“ |

Findet eine Suche aus einfachen Wörtern nichts und hat PostgreSQL `pg_trgm`, folgt eine Ähnlichkeitssuche (Teilwörter und Tippfehler in Titel, Ort, Name, Organisation, E-Mails; Wörter ab 3 Zeichen); das Ergebnis weist darauf hin. Filter: Account, Collection, Typ, Zeitraum (Termine und Aufgaben, die den Zeitraum überlappen; Kontakte werden nicht nach Datum gefiltert), gelöschte Einträge einschließen und „alle Versionen“ (findet Text, der nur in einer älteren Version stand, und verlinkt diese). Ergebnisse sind als GET-URL speicherbar, 25 pro Seite, gezählt bis 1000. Benutzer sehen nur Treffer aus ihnen zugewiesenen Accounts.

### Export

Account- und Collection-Seiten haben einen Button „exportieren (ZIP)“; die Export-Seite bietet zusätzlich einen Zeitpunkt und „gelöschte Einträge einschließen“. Jeder Export wird protokolliert und gestreamt (keine temporären Dateien). Inhalt der ZIP-Datei:

```
<account>/<collection>/<uid>.ics|.vcf   eine Datei pro Eintrag (bereinigte, kollisionsfreie Namen)
<account>/<collection>/deleted/…        gelöschte Einträge (nur mit „gelöschte einschließen“)
<account>/<collection>.ics              ein VCALENDAR mit allen Terminen/Aufgaben (VTIMEZONEs dedupliziert)
<account>/<collection>.vcf              alle vCards eines Adressbuchs
manifest.json                           Exportzeit, Instanz, App-Version, Zeitpunkt,
                                        pro Datei: uid, href, Version, sha256, fetched_at, deleted
```

Mit Zeitpunkt (in `ARCHIVER_TIMEZONE`) wird jeder Eintrag in der damals aktuellen Version exportiert, zu diesem Zeitpunkt gelöschte Einträge fehlen (oder landen in `deleted/`), später angelegte sind nicht enthalten. Auf der CLI (als Admin, Audit-Akteur `cli`):

```sh
arch export --account 1 --out - > alice.zip
arch export --account 1 --collection 3 --at 2026-11-01T12:00:00+01:00 --include-deleted --out - > kalender-november.zip
```

`--out DATEI` überschreibt keine vorhandene Datei; mit dem schreibgeschützten Container-Dateisystem `--out -` verwenden.

### Wiederherstellung

Admins stellen eine Sammlung im Stand eines Zeitpunkts, ausgewählte Einträge oder eine einzelne Version in eine **neue** Sammlung auf dem Server wieder her (Sammlungsseite „Wiederherstellen…“, Eintragsseite oder `archiver restore`). Vorher auf der Kontoseite einen Schreib-Zugang hinterlegen oder mit `archiver account restore-credential set --id N`. Details, Garantien und Hinweise zu Providern: [docs/restore.de.md](docs/restore.de.md).

Schlüsselwechsel, Backups und Wiederherstellung des Archivs selbst: [docs/operations.de.md](docs/operations.de.md).

## Upgrade

1. Datenbank sichern (`pg_dump -Fc`, siehe [docs/operations.de.md](docs/operations.de.md)) und den Master-Key aufbewahren.
2. `docker compose pull && docker compose up -d`. Migrationen laufen beim Start, jede in einer eigenen Transaktion; schlägt eine fehl, bleibt der vorherige Stand erhalten und die App startet nicht. Downgrades werden nicht unterstützt.
3. Release Notes in [CHANGELOG.md](CHANGELOG.md) lesen.

**0.7 → 0.8**: sieben Migrationen. `0009` ergänzt die Spalte mit den Vorkommen und füllt sie mit einem `UPDATE` für alle Termin-/Aufgaben-Versionen (etwa 20 s pro Million Versionen); `0010` zählt Einträge und Versionen pro Sammlung einmalig; `0013` schreibt die Tabelle `item_versions` einmal neu, um den gefalteten Suchtext zu speichern (etwa 35 s pro 600 000 Versionen, braucht freien Speicherplatz etwa in Tabellengröße). Nach dem Start liest `serve` Datum und Wiederholungen aller archivierten Termine einmalig im Hintergrund neu (Log „re-extraction finished“, Audit `archive.reextract`; etwa 15 Minuten für 200 000 Einträge mit 20 000 langen Serien); bis dahin treffen Serientermine den Datumsfilter nur beim ersten Vorkommen. Die dauerhaften Metrik-Zähler starten mit den vorhandenen Daten. Konfigurationsänderungen sind nicht nötig.

## FAQ

**Ändert der Archiver jemals meine Kalender?** Der Sync liest nur. Geschrieben wird nur bei einer Wiederherstellung, die ein Admin startet, und auch dann werden nur neue Sammlungen angelegt und per `PUT` mit `If-None-Match: *` befüllt (nie `DELETE`, `PROPPATCH` oder Überschreiben).

**Was passiert, wenn ich einen Termin auf dem Server lösche?** Das Archiv markiert ihn als gelöscht (mit Zeitpunkt) und behält alle Versionen. Exporte im Stand vor der Löschung enthalten ihn; Exporte mit „Gelöschte einschließen“ und der Archiv-Browser zeigen ihn. Verschwinden viele Einträge auf einmal, fragt der Sicherheitsmechanismus zuerst einen Admin.

**Können Benutzer die Kalender anderer sehen?** Nein. Benutzer sehen nur die Archiv-Konten, die ein Admin ihnen zugewiesen hat; Admins sehen alles.

**Ich habe den Master-Key verloren.** Die archivierten Inhalte bleiben les- und exportierbar, die gespeicherten Passwörter und TOTP-Geheimnisse aber nicht: alle Konto-Passwörter neu eingeben und 2FA mit `archiver user reset-2fa` zurücksetzen. Siehe [docs/operations.de.md](docs/operations.de.md).

**Welche Server werden unterstützt?** Stalwart (durchgehend getestet) und Mailcow/SOGo (API gemockt; ein Test mit echter Installation steht für 1.0 aus). Andere CalDAV/CardDAV-Server funktionieren als „generische“ Server ohne Import-Assistent.

**Warum steht meine Outlook-Serie zur falschen Uhrzeit?** Nicht mehr: Windows-Zeitzonennamen wie `W. Europe Standard Time` und eigene `VTIMEZONE`-Definitionen werden ausgewertet (0.8). Bestehende Archive werden nach dem Upgrade einmal neu gelesen.

**Wie groß wird die Datenbank?** Etwa die Rohgröße aller Versionen mal 2,5–4 (Suchindex, Trigramm-Index, Vorkommen). Das Testarchiv mit 200 000 Einträgen / 600 000 Versionen belegt etwa 2 GB. Siehe [docs/performance.md](docs/performance.md) (englisch).

## Einschränkungen

- Quellen: Mailcow und Stalwart mit Provider; andere Server nur als manuelle „generische“ Konten. Noch kein OIDC-Login.
- Archivzeiten sind die Zeitpunkte, zu denen ein Sync eine Änderung gesehen hat, nicht die Änderungszeiten des Servers; Änderungen zwischen zwei Syncs werden zu einer Version zusammengefasst.
- Die Expansion von Serien ist begrenzt (1000 Vorkommen, 10 Jahre nach dem späteren Zeitpunkt aus DTSTART und Archivierung); darüber hinaus und bei nicht unterstützten Regeln (BYWEEKNO, SECONDLY) trifft eine Serie jeden Zeitraum nach ihrem letzten berechneten Vorkommen.
- Löschungen aus der Zeit vor 0.3 (M3) sind nur als ihr letztes Intervall bekannt.
- Bei Servern, die Schreibrechte falsch melden (Stalwart), kann die Wiederherstellung die Rechte nicht vorab prüfen; der Auftrag schlägt dann sauber fehl, ohne etwas anzulegen.
- Benachrichtigungen, CLI-Ausgaben und Logs gibt es nur auf Englisch.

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
| `ARCHIVER_EXPORT_CONCURRENCY` | `2` | Gleichzeitig laufende ZIP-Exporte in der Web-Oberfläche; weitere Anfragen erhalten „429 Too many requests“ |
| `ARCHIVER_RESTORE_CONCURRENCY` | `2` | Parallele PUT-Anfragen pro Wiederherstellung (1–16); Aufträge teilen sich außerdem das Limit pro Server mit den Syncs |
| `ARCHIVER_RESTORE_PREFIX` | `Restored-` | Präfix wiederhergestellter Sammlungen (`Restored-2026-12-06 1012 Arbeit`), höchstens 40 Zeichen |
| `ARCHIVER_DELETE_GUARD_PERCENT` | `50` | Sicherheitssperre: nie mehr als diesen Anteil (%) einer Collection in einem Sync als gelöscht markieren … |
| `ARCHIVER_DELETE_GUARD_MIN` | `10` | … wenn das zugleich mehr als so viele Einträge sind |
| `ARCHIVER_DAV_MAX_RESPONSE_MIB` | `50` | Maximale Größe einer DAV-Antwort |
| `ARCHIVER_DAV_MAX_RESOURCE_MIB` | `10` | Maximale Größe eines Termins/einer Aufgabe/eines Kontakts |
| `ARCHIVER_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `ARCHIVER_TRUSTED_PROXIES` | – | Kommagetrennte CIDRs, deren `X-Forwarded-*`-Header vertraut wird |
| `ARCHIVER_BASE_URL` | – | Öffentliche URL, z. B. `https://archive.example.com`. Dient auch der CSRF-Origin-Prüfung und bei https für sichere Cookies |
| `ARCHIVER_COOKIE_SECURE` | `auto` | `auto` (sichere Cookies, wenn `ARCHIVER_BASE_URL` https ist), `true` oder `false` |
| `ARCHIVER_SESSION_IDLE_TIMEOUT` | `2h` | Web-Sitzung endet nach so langer Inaktivität (≥ 5m) |
| `ARCHIVER_SESSION_MAX_AGE` | `24h` | Absolute Lebensdauer einer Web-Sitzung (≥ 5m) |
| `ARCHIVER_INSTANCE_NAME` | `caldav-carddav-archiver` | Wird in der Oberfläche angezeigt und als TOTP-Aussteller verwendet |
| `ARCHIVER_TIMEZONE` | `UTC` | IANA-Zeitzone (z. B. `Europe/Berlin`), in der die Oberfläche Zeitstempel anzeigt; gespeichert wird weiterhin UTC. Ungültige Namen brechen den Start ab |
| `ARCHIVER_METRICS` | `off` | `on` liefert Prometheus-Metriken unter `/metrics` (siehe [docs/operations.de.md](docs/operations.de.md)) |
| `ARCHIVER_METRICS_TOKEN` | – | Bearer-Token für `/metrics` (Geheimnis, ≥ 16 Zeichen). Pflicht bei `ARCHIVER_METRICS=on`, außer `ARCHIVER_METRICS_ADDR` ist gesetzt |
| `ARCHIVER_METRICS_ADDR` | – | Eigene Listen-Adresse nur für `/metrics`, z. B. `127.0.0.1:9090` (ein gesetztes Token gilt trotzdem) |
| `ARCHIVER_METRICS_ACCOUNT_LABELS` | `id` | `id` (nur Account-ID als Label) oder `email` (zusätzlich die Account-Adresse) |

Die Web-Oberfläche braucht `ARCHIVER_DATABASE_URL` und `ARCHIVER_MASTER_KEY`; ohne beide wird nur eine „Nicht konfiguriert“-Seite ausgeliefert.

## Sicherheitshinweise

- Distroless-nonroot-Image, schreibgeschütztes Root-Dateisystem, alle Capabilities entfernt, `no-new-privileges`.
- Strikte CSP ohne Inline-Script/-Style, keine Drittanbieter-Assets; HSTS nur hinter TLS.
- Web-Login: Argon2id-Passwort-Hashes, TOTP (Pflicht für Admins) mit Einmal-Wiederherstellungscodes, serverseitige Sitzungen (`HttpOnly`, `SameSite=Strict`, Leerlauf- und absolutes Timeout, neue Sitzungs-ID bei Login und nach 2FA), CSRF-Tokens plus Same-Origin-Prüfung, Login-Drosselung pro IP und Benutzername plus Kontosperre. Jede Archivabfrage ist auf die Accounts beschränkt, die ein Benutzer sehen darf.
- Geheimnisse nur per Umgebung oder `_FILE`, nie im Log. DAV-Zugangsdaten werden AES-256-GCM-verschlüsselt gespeichert.
- Der DAV-Client spricht nur mit dem konfigurierten Server (keine Redirects auf andere Hosts), prüft TLS standardmäßig und begrenzt Antwortgrößen und XML-Tiefe.
- Archivsicherheit: Es wird nie etwas endgültig gelöscht; Massenlöschungen und verschwundene Collections hält eine Sperre zurück (siehe [docs/architecture.md](docs/architecture.md)).
- Schwachstellen bitte privat melden: siehe [SECURITY.md](SECURITY.md).

## Entwicklung

Siehe [CONTRIBUTING.md](CONTRIBUTING.md) (englisch). Kurz: `make test lint build`. Integrationstests (Postgres + Stalwart): `make test-integration`, siehe [CLAUDE.md](CLAUDE.md).

## Lizenz

[AGPL-3.0-only](LICENSE). Das mitgelieferte htmx steht unter 0BSD (`internal/web/static/htmx.LICENSE`).
