# Provider-Anbindung (Mailcow, Stalwart)

Englische Version mit allen Quellen: [providers.md](providers.md).

Der Archiver liest Kalender und Adressbücher per CalDAV/CardDAV. Die Verwaltungs-API des Mailservers („Provider“) dient nur dazu, für den Import-Assistenten **Konten aufzulisten**. Es wird nie etwas beim Provider geschrieben.

| | Stalwart (v1.x) | Mailcow (SOGo) | Generisch |
|---|---|---|---|
| Konten auflisten | JMAP-Verwaltungs-API (`urn:stalwart:jmap`) | REST `GET /api/v1/get/mailbox/all` | nein (manuell) |
| API-Zugang | API-Schlüssel (Bearer) oder `user:passwort` | Header `X-API-Key`, schreibgeschützter Schlüssel | — |
| Dienstkonto | ja: Master-Login `benutzer%dienst` mit `impersonate` | **nein** | nein |
| App-Passwörter | ja | ja, Protokoll „DAV“ | ja |

## Was gespeichert wird

Am Server: Basis-URL, optionale API-URL, TLS-Optionen, **API-Schlüssel** und optionales **Dienstkonto-Passwort** (beide AES-256-GCM mit dem Master-Key verschlüsselt, von `rotate-key` erfasst), der Login des Dienstkontos sowie Zeitpunkt und Fehler der letzten API-Prüfung. Pro importiertem Konto: E-Mail, Anzeigename, Provider-ID, Herkunft „provider“ und entweder ein eigenes verschlüsseltes App-Passwort oder keins (Dienstkonto-Modus). Geheimnisse sind in der Oberfläche nur schreibbar, werden nie protokolliert, nie in URLs oder versteckte Felder geschrieben. Der Assistent speichert seinen Zustand (Kontoliste und Auswahl, keine Geheimnisse) serverseitig, an die Sitzung gebunden, mit 1 h Ablauf.

## Stalwart (geprüft mit v1.2.3)

**Auflisten mit minimalen Rechten:** Konto (z. B. `archiver-api@example.com`) mit Rolle *Custom* und nur den Berechtigungen `authenticate`, `sysAccountQuery`, `sysAccountGet` (plus `sysApiKeyCreate` nur zum Anlegen des Schlüssels). Als dieses Konto einen API-Schlüssel mit eigener Berechtigungsmenge `Replace` = `authenticate`, `sysAccountQuery`, `sysAccountGet` erzeugen und am Server hinterlegen. Geprüft: Der Schlüssel listet alle Konten (seitenweise), alle Schreibaufrufe werden mit `forbidden` abgewiesen. Der Recovery-Admin ist kein Verzeichniskonto und kann keine API-Schlüssel besitzen.

**Dienstkonto:** Konto nur mit `authenticate` + `impersonate`. Der Archiver meldet sich als `alice@example.com%archiver@example.com` mit dem Passwort von `archiver` an. Geprüft: mit `impersonate` 207, ohne 403. Achtung: `impersonate` erlaubt Lese- **und Schreibzugriff** auf alle Postfächer, Kalender und Kontakte des Servers. Eigenes Konto, langes Zufallspasswort, keine weiteren Rechte, wenn möglich `allowedIps` setzen. Sonst App-Passwörter pro Benutzer verwenden.

## Mailcow (geprüft mit mailcow-dockerized 2026-11b, SOGo 5.12.13)

- **API-Schlüssel:** *System › Konfiguration › Zugang › Administratoren*, Karte *API*: **Read-Only**, nur die IP des Archiver-Hosts freigeben. Header `X-API-Key`. Falscher Schlüssel → 401 „authentication failed“, IP nicht freigegeben → 401 „api access denied for ip …“. Fehlversuche landen bei fail2ban; der Archiver wiederholt nie automatisch.
- **Auflisten:** `GET /api/v1/get/mailbox/all` (Array, `{}` wenn leer, keine Seiten). `active` 1 = aktiv, 0 = inaktiv, 2 = Login gesperrt (als inaktiv angezeigt); `attributes.shared=1` = geteiltes Postfach.
- **DAV:** SOGo unter `/SOGo/dav/<postfach>/`. Pro Postfach ein **App-Passwort nur mit Protokoll „DAV“** anlegen (*Postfach › App-Passwörter*).
- **Dienstkonto: nicht unterstützt.** `sogo-auth.php` akzeptiert bei DAV-Basic-Auth nur den Login des jeweiligen Postfachs (Admin-/Domain-Admin-Logins → 401); „Als Postfach-Benutzer anmelden“ ist eine reine Web-Sitzungsfunktion; `SOGoSuperUsernames` ist laut Maintainern keine unterstützte Funktion (Issue #1388). Deshalb bietet die Oberfläche für Mailcow nur App-Passwörter an.

Geprüft am 2026-12-08 gegen mailcow-dockerized `2026-11b` (Commit `4721f2e`, `sogo:5.12.13-1`) mit dem Docker-Image und `make test-mailcow` (Build-Tags `integration,mailcow`, nie in CI). Details und Belege in der englischen Fassung, Abschnitt *Verified against mailcow-dockerized 2026-11b*.

- **Minimale Rechte:** Read-Only-Schlüssel mit freigegebener Archiver-IP reicht (Schreibaufrufe → 403); pro Postfach ein App-Passwort nur mit „DAV“ (es öffnet nur das eigene Postfach).
- **TLS:** Das automatisch erzeugte selbstsignierte Zertifikat von mailcow hat nur einen CN, keinen SAN; Go lehnt es auch als vertrauenswürdige CA ab. Ein Zertifikat mit SAN verwenden (Let's Encrypt oder eigene CA im Feld *CA-Zertifikat* des Servers), notfalls für diesen Server die TLS-Prüfung abschalten.
- **API:** Antworten wie dokumentiert (401/403/404, IP-Sperre 401 „api access denied for ip …“). **Ohne** `X-API-Key` antwortet mailcow 200 mit leerem Body; der Archiver wertet das jetzt als Fehler („API-Schlüssel nicht angekommen“) statt als „keine Postfächer“. `active=2`: als inaktiv gelistet, DAV antwortet 401. Gelöschte Postfächer verschwinden aus der Liste und werden als entfernt gemeldet.
- **DAV:** Die Well-Known-Weiterleitung von mailcow kopiert die Basic-Auth-Zugangsdaten in die `Location`-URL; der Archiver nutzt für importierte Konten den Principal-Hinweis, verwirft Benutzerinfos aus URLs und schreibt keine Weiterleitungsziele in Fehler oder Logs. Der persönliche Kalender meldet `calendar` **und** `schedule-outbox` und wurde früher übersprungen (behoben). Das globale Adressbuch `Contacts/<Domain>/` (alle Postfächer, ohne `sync-collection`) wird für mailcow nicht archiviert. `sync-collection`, ungültige Sync-Token (Rückfall auf vollständige Liste ohne falsche Löschungen) und der Löschschutz funktionieren.
- **fail2ban:** 10 Fehlversuche in 600 s sperren die IP für 1800 s; falsche Zugangsdaten also beheben statt weiterlaufen lassen.
- **Nicht geprüft:** von anderen geteilte Kalender/Adressbücher (Freigaben werden in der SOGo-Weboberfläche verwaltet) und geteilte Postfächer (`attributes.shared`; auf der Testinstanz gab es keins).
