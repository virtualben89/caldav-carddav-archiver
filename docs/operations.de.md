# Betrieb

Der Alltag mit dem Archiv: Zeitplanung, Sicherheitsmechanismus für Löschungen, Benachrichtigungen, Metriken, Aufbewahrung, endgültiges Löschen und Audit-Log. English version: [operations.md](operations.md).

## Zeitplanung und Fehler

- Jeder Account synchronisiert einmal pro Intervall (`ARCHIVER_SYNC_INTERVAL` oder eigenes Intervall) in einem **festen Zeitschlitz**: ein Hash der Account-ID ergibt einen stabilen Versatz innerhalb des Intervalls, sodass 200 Accounts mit 1 h Intervall über die Stunde verteilt laufen statt alle um :00. Zwischen zwei Läufen liegt mindestens ein halbes Intervall.
- Nach **fehlgeschlagenen Läufen in Folge** verdoppelt sich die Wartezeit: Intervall, 2×, 4×, … höchstens 24 h (oder das Intervall, wenn es länger ist). Jeder nicht fehlgeschlagene Lauf setzt den Zähler zurück. Account-Liste und -Seite zeigen Fehlschläge und nächsten Versuch; „Jetzt synchronisieren“ geht immer.
- „Alle fehlgeschlagenen erneut testen“ (Account-Liste und Ergebnisseite des Imports) wiederholt den Verbindungstest aller Accounts mit fehlgeschlagener letzter Synchronisierung (8 parallel) und kann erfolgreiche aktivieren.
- Auf der Account-Seite unter „Anmeldung“ lässt sich zwischen eigenem App-Passwort und dem Service-Account des Servers (Stalwart) wechseln.

## Zurückgehaltene Löschungen (Sicherheitsmechanismus)

Eine Synchronisierung übernimmt keine Löschungen, wenn mehr als `ARCHIVER_DELETE_GUARD_PERCENT` % (und mehr als `ARCHIVER_DELETE_GUARD_MIN`) der Einträge einer Collection auf einmal verschwinden, eine vollständige Auflistung leer ist, obwohl das Archiv Einträge hat (auch der Fall „Server ohne Sync-Token, Collection geleert“), oder alle Collections eines Typs fehlen. Der Lauf ist „teilweise“, nichts geht verloren.

Die Seite *Zurückgehaltene Löschungen* (`/admin/guards`, verlinkt im Dashboard, in der Account-Liste und auf der Account-Seite) zeigt jede betroffene Collection mit Zahlen und den zurückgehaltenen Einträgen:

- **Löschungen übernehmen**: Die nächste Synchronisierung dieser Collection überspringt den Mechanismus einmal und markiert die Einträge als gelöscht (Versionen bleiben im Archiv). Audit: `guard.approve` und `guard.applied`.
- **Archivstand behalten**: Die Einträge bleiben aktiv; ihr Fehlen wird ignoriert, bis sie wieder auf dem Server erscheinen. Audit: `guard.keep`.

## Benachrichtigungen

*Einstellungen → Benachrichtigungen* (Admins). Jeder Kanal hat eine Auswahl an Ereignissen und eine Mindestschwere (Info < Warnung < Fehler). Geheimnisse (SMTP-Passwort, Tokens, HMAC-Geheimnis) werden wie Account-Zugangsdaten verschlüsselt (AAD `notification_channels:<id>:secrets`, `rotate-key` verschlüsselt sie neu) und nie wieder angezeigt; ein leeres Feld behält den gespeicherten Wert.

| Ereignis | Schwere | Wann |
|---|---|---|
| `sync_failed` | Fehler | ein Account hat N Fehlschläge in Folge (N = „benachrichtigen nach“, Standard 2) — einmal pro Fehlerserie |
| `sync_recovered` | Info | erster guter Lauf nach gemeldetem Fehler — einmal |
| `guard_triggered` | Warnung | Löschungen in einer Collection zurückgehalten — einmal bis zur Auflösung |
| `account_removed` | Warnung | täglicher Anbieter-Check (Server mit API-Key): archivierter Account fehlt oder ist inaktiv — einmal, bis er zurück ist |
| `retention_done` | Info | ein Aufbewahrungslauf hat Daten gelöscht |
| `key_rotated` | Info | `archiver rotate-key` ist fertig |
| `login_lockout` | Warnung | ein Web-Benutzer wurde nach Fehlanmeldungen gesperrt — höchstens einmal pro Sperrzeit |
| `admin_created` | Warnung | ein Benutzer wurde als Admin angelegt oder zum Admin gemacht (Web oder CLI) |
| `restore_finished` | Info (Warnung bei teilweise) | eine Wiederherstellung ist beendet; Anzahl geschrieben/fehlgeschlagen ([restore.de.md](restore.de.md)) |
| `restore_failed` | Fehler | eine Wiederherstellung ist fehlgeschlagen (z. B. Sammlung konnte nicht angelegt werden) |

Ereignisse landen in einer Warteschlange in der Datenbank (so melden auch CLI-Befehle wie `rotate-key`) und `serve` stellt sie alle paar Sekunden zu, jeden Kanal mit eigenem Worker (bis zu 8 Kanäle gleichzeitig, Nachrichten eines Kanals in Reihenfolge), sodass ein hängendes Ziel die anderen nie aufhält: bis zu 5 Versuche mit Backoff (30 s, 2 min, 8 min, 32 min), höchstens 200 wartende pro Kanal (darüber werden neue als „queue full“ protokolliert). Die Kanalseite zeigt das Zustellprotokoll (letzte 100 pro Kanal) und bietet „Test-Benachrichtigung senden“. Nachrichten erscheinen in der Instanzsprache der Benachrichtigungsseite und enthalten Instanzname, Account-Adressen, Zahlen und kurze Fehlertexte — nie Inhalte von Einträgen oder Geheimnisse — sowie einen Link, wenn `ARCHIVER_BASE_URL` gesetzt ist.

Ausgehendes HTTP: nur http/https, 15 s Timeout, höchstens 3 Weiterleitungen und nur innerhalb desselben Origins (kein https → http, Tokens gehen nie an einen anderen Host), Antworten werden bis 64 KiB gelesen, kein Proxy. Private und LAN-Adressen sind absichtlich erlaubt (Gotify im LAN ist der Hauptfall). Folge (SSRF): Ein Admin kann den Server POST-Anfragen an interne Adressen schicken lassen — die Kanal-Konfiguration ist Admins vorbehalten und wird protokolliert; die Admin-Rolle nur an Personen vergeben, denen man auch dieses Netz anvertraut. Fehler im Protokoll enthalten nur Host und Status, nie Pfad/Query der URL.

### Gotify

In Gotify eine Application anlegen, dann einen Kanal vom Typ Gotify: URL `https://gotify.example.lan`, Token = Application-Token. Priorität 0 richtet sich nach der Schwere (Info 2, Warnung 5, Fehler 8).

### ntfy

URL = Server-Wurzel (`https://ntfy.sh` oder eigener Server), Topic, optional Tags. Authentifizierung: keine, Access-Token (`tk_…`) oder Benutzer/Passwort. Nachrichten werden als JSON an die Server-Wurzel gesendet; Priorität 0 richtet sich nach der Schwere (2/3/4). Auf öffentlichen Servern wirkt der Topic-Name wie ein Passwort: lang und zufällig wählen.

### SMTP

Host und Port, STARTTLS (587), implizites TLS (465) oder keine Verschlüsselung (nur im vertrauenswürdigen Netz: das Passwort ginge im Klartext), optional Benutzer/Passwort (AUTH PLAIN, über unverschlüsselte Verbindungen nur bei ausdrücklich gewähltem „keine“), Absender, 1–20 Empfänger und optional ein CA-Zertifikat (PEM) für interne Mailserver. Zertifikate werden immer geprüft.

### Generischer Webhook

`POST` mit `Content-Type: application/json`, optional `Authorization: Bearer …` oder eigener Header mit geheimem Wert, optional Signatur. Body (Version 1) wie in [operations.md](operations.md#generic-webhook) gezeigt: `version`, `id`, `event`, `severity`, `time`, `instance`, `title`, `message`, `link`, `params`.

Mit Signatur trägt die Anfrage `X-Archiver-Timestamp` (Unix-Sekunden) und `X-Archiver-Signature: sha256=<hex>` = HMAC-SHA256(Geheimnis, Zeitstempel + „.“ + roher Body). Beim Empfänger zeitkonstant vergleichen und alte Zeitstempel (z. B. > 5 Minuten) gegen Wiederholung ablehnen.

## Metriken

Standardmäßig aus. `ARCHIVER_METRICS=on` liefert das Prometheus-Textformat entweder

- auf dem Hauptport unter `/metrics`, dann ist `ARCHIVER_METRICS_TOKEN` (oder `_FILE`) **Pflicht** und jeder Abruf braucht `Authorization: Bearer <Token>`, oder
- auf einer eigenen Adresse `ARCHIVER_METRICS_ADDR` (z. B. `127.0.0.1:9090` oder eine interne Docker-Netz-Adresse), die nur `/metrics` ausliefert (ein gesetztes Token gilt trotzdem).

```yaml
scrape_configs:
  - job_name: caldav-carddav-archiver
    scheme: https
    metrics_path: /metrics
    authorization:
      credentials_file: /etc/prometheus/archiver_token
    static_configs:
      - targets: ["archive.example.com"]
```

Metriken und Labels: siehe Tabelle in [operations.md](operations.md#metrics). **Dauerhafte Zähler**: `archiver_sync_runs_total`, `archiver_notifications_total`, `archiver_exports_total`, `archiver_retention_deleted_total`, `archiver_restore_jobs_total` und `archiver_restore_items_total` liegen in der Datenbank (`metric_totals`, jede Erhöhung, auch aus CLI-Befehlen). Sie überstehen Neustarts und jede Instanz meldet dieselben Werte (bei mehreren Replikaten `max()` statt `sum()` verwenden); nach dem Update auf 0.8 starten sie mit dem, was die Datenbank noch weiß. **Pro Prozess** (Neustart = 0): `archiver_login_failures_total`, `archiver_sync_duration_seconds`, `archiver_scheduler_active` und die DB-Pool-Werte. Werte pro Account kommen aus der Datenbank und werden 30 s zwischengespeichert. Kardinalität: sechs Serien pro Account; mit `ARCHIVER_METRICS_ACCOUNT_LABELS=email` kommt die Adresse als Label hinzu (personenbezogene Daten im Monitoring — der Standard `id` vermeidet das). Beispiel-Alerts: `archiver_account_consecutive_failures > 2`, `time() - archiver_account_last_success_timestamp_seconds > 86400`, `archiver_withheld_deletion_collections > 0`.

## Aufbewahrung

Standardmäßig unbegrenzt. Eine Standardfrist (Einstellungen) gilt für alle Accounts ohne eigene (Account-Seite → Aufbewahrung). Ein täglicher Job (und „Aufbewahrung jetzt anwenden“) entfernt mit Grenze = jetzt − N Tage:

- **alte Versionen**, sobald eine neuere Version an oder vor der Grenze archiviert wurde — die **aktuelle Version bleibt immer**;
- **auf dem Server gelöschte Einträge**, deren Löschung an oder vor der Grenze liegt (oder deren Collection bis dahin entfernt wurde), vollständig mit Versionen und Löschhistorie;
- vor der Grenze beendete Löschzeiträume und geleerte entfernte Collections.

Exporte zu einem Zeitpunkt bleiben für jeden Zeitpunkt innerhalb des Fensters (≥ Grenze) exakt. Frühere Zeitpunkte sind nicht mehr rekonstruierbar: Die Grenze steht als „frühester rekonstruierbarer Zeitpunkt“ auf der Account-Seite und im Exportformular. Vor der Grenze gelöschte Einträge fehlen auch in Exporten mit „gelöschte einschließen“. Eine kürzere Frist zeigt vor dem Speichern eine Vorschau dessen, was der nächste Lauf löscht. Läufe arbeiten in Stapeln, nehmen die Sync-Sperre des Accounts (eine laufende Synchronisierung verschiebt sie), werden mit Zahlen protokolliert und melden `retention_done`.

Die Aufbewahrung des Audit-Logs (Einstellungen) löscht ältere Einträge täglich und protokolliert das (`audit.retention`). Standard: unbegrenzt.

## Account endgültig löschen (DSGVO)

Account-Seite → „Archiv endgültig löschen“: zur Bestätigung die Adresse des Accounts eingeben. Löscht alle Collections, Einträge, Versionen, Löschhistorie und Sync-Läufe des Accounts; optional auch den Account samt Benutzerzuordnungen, sonst wird er deaktiviert (aktivieren, um wieder zu archivieren). Der Audit-Eintrag `account.purge` enthält nur IDs und Zahlen. CLI:

```sh
archiver account purge --id 7 --confirm alice@example.com [--delete-account]
```

Gelöschte Daten stecken bis zu deren Ablauf noch in **Datenbank-Backups** — die Aufbewahrung der Backups entsprechend planen.

## Audit-Log

*Audit-Log* (Admins): neueste zuerst, 50 pro Seite (Keyset-Paging), Filter für Akteur, Aktion, Zieltyp/-ID, Zeitraum (in `ARCHIVER_TIMEZONE`) und Freitext (Akteur, Aktion, Ziel, Details), übersetzte Aktionsnamen, Details als formatiertes JSON. „CSV herunterladen“ streamt alle passenden Einträge; Zellen, die mit `=`, `+`, `-`, `@`, Tab oder CR beginnen, erhalten ein vorangestelltes `'` gegen Formel-Injection. Downloads werden protokolliert (`audit.export`). Jeder Benutzer sieht seine eigenen Sicherheitsereignisse (Anmeldungen, 2FA, Passwort, Sitzungen) im Profil.

## Backups

Das Archiv besteht aus der PostgreSQL-Datenbank und dem Master-Key. Beides sichern, **getrennt**:

- **Datenbank**: täglich `pg_dump -Fc` (oder WAL-Archivierung / Snapshots bei großen Archiven), mit der Compose-Datei:

  ```sh
  docker compose exec -T db pg_dump -U archiver -Fc archiver > archive-$(date +%F).dump
  ```

- **Master-Key** (`secrets/master_key`, `ARCHIVER_MASTER_KEY`): Er entschlüsselt DAV-Passwörter, Wiederherstellungs-Zugänge, API-Keys, Dienstkonto-Geheimnisse, TOTP-Geheimnisse und Benachrichtigungs-Geheimnisse. Die Archivinhalte (Termine, Kontakte, Versionen) sind Klartext und ohne Key lesbar. **Ohne den Key sind diese Geheimnisse verloren**: Das Archiv bleibt durchsuch- und exportierbar, aber jedes Konto braucht sein Passwort neu und Benutzer müssen TOTP neu einrichten (`archiver user reset-2fa`). Den Key im Passwortmanager oder Secret-Store aufbewahren, nie neben den Dumps.

**Archiv wiederherstellen** (Notfall, neuer Host):

```sh
docker compose up -d db                                  # leere Datenbank, gleiche oder neuere Version
docker compose exec -T db pg_restore -U archiver -d archiver --clean --if-exists --no-owner < archive-2026-12-07.dump
docker compose up -d app                                 # gleicher Master-Key; Migrationen laufen beim Start
```

In eine **leere** Datenbank mit demselben Master-Key einspielen. Eine neuere Version migriert das Schema beim Start; Downgrades werden nicht unterstützt (nie eine ältere Version auf einen Dump einer neueren loslassen). Die Wiederherstellung regelmäßig testen (z. B. in einem Wegwerf-Compose-Projekt) und Dashboard-Zahlen sowie einen Beispiel-Export prüfen.

**Schlüsselwechsel** (z. B. wenn jemand mit Kenntnis des Keys geht):

1. Neuen Key erzeugen: `openssl rand -base64 32 > secrets/master_key.new`.
2. `archiver rotate-key` mit `ARCHIVER_MASTER_KEY` = neuer und `ARCHIVER_MASTER_KEY_OLD` = alter Key ausführen. Alle Geheimnisse werden in einer Transaktion neu verschlüsselt (alles oder nichts), protokolliert (`key.rotate`) und gemeldet (`key_rotated`).
3. `serve` nur mit dem neuen Key neu starten.
4. Den alten Key aufheben, bis alle damit verschlüsselten Backups abgelaufen sind.

Endgültig gelöschte Daten (Konto löschen, Aufbewahrung) stecken bis zu deren Ablauf in älteren Dumps.

## Reverse Proxy

Die App spricht HTTP auf Port 8080 (in `compose.yaml` an 127.0.0.1 gebunden). Davor einen TLS-terminierenden Proxy setzen und

- `ARCHIVER_BASE_URL=https://archive.example.com` setzen: sichere `__Host-`-Cookies, Origin-Prüfung gegen CSRF und HSTS (`max-age=63072000; includeSubDomains`, bei jeder Antwort, Browser ignorieren es über http);
- `ARCHIVER_TRUSTED_PROXIES` auf Adresse oder Netz des Proxys: Nur dann gelten `X-Forwarded-For` (Client-IP für Anmeldebremse und Audit) und `X-Forwarded-Proto`. Leer lassen, wenn der Proxy kein festes Netz hat; nie `0.0.0.0/0`.

Lange Exporte streamen minutenlang: lange Lese-Timeouts für `/export`, keine Pufferung. Beispiele für Traefik, Caddy und nginx: siehe [operations.md](operations.md#reverse-proxy).

## Container-Härtung

Das Image ist distroless `nonroot` ohne Shell und braucht keinen beschreibbaren Pfad. Betrieb wie in `compose.yaml`: `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, `tmpfs: /tmp` (von der App nicht genutzt, Exporte streamen direkt). PostgreSQL bleibt im internen Netz. Der E2E-Test jeder Version läuft komplett mit genau diesen Einstellungen.

## Überwachung

Metriken auf einer eigenen internen Adresse einschalten (`ARCHIVER_METRICS=on`, `ARCHIVER_METRICS_ADDR=0.0.0.0:9090` in einem nur mit Prometheus geteilten Netz, optional `ARCHIVER_METRICS_TOKEN_FILE`), dann Scrape-Job und Alerts wie in [operations.md](operations.md#monitoring). Lebens-/Bereitschaftsprüfung: `GET /healthz` und `/readyz`; der Docker-`HEALTHCHECK` nutzt `archiver healthcheck`.
