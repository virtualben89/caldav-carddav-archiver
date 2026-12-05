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

## Mailcow (nur gegen Dokumentation und Quellcode geprüft, nicht gegen eine echte Instanz)

- **API-Schlüssel:** *System › Konfiguration › Zugang › Administratoren*, Karte *API*: **Read-Only**, nur die IP des Archiver-Hosts freigeben. Header `X-API-Key`. Falscher Schlüssel → 401 „authentication failed“, IP nicht freigegeben → 401 „api access denied for ip …“. Fehlversuche landen bei fail2ban; der Archiver wiederholt nie automatisch.
- **Auflisten:** `GET /api/v1/get/mailbox/all` (Array, `{}` wenn leer, keine Seiten). `active` 1 = aktiv, 0 = inaktiv, 2 = Login gesperrt (als inaktiv angezeigt); `attributes.shared=1` = geteiltes Postfach.
- **DAV:** SOGo unter `/SOGo/dav/<postfach>/`. Pro Postfach ein **App-Passwort nur mit Protokoll „DAV“** anlegen (*Postfach › App-Passwörter*).
- **Dienstkonto: nicht unterstützt.** `sogo-auth.php` akzeptiert bei DAV-Basic-Auth nur den Login des jeweiligen Postfachs (Admin-/Domain-Admin-Logins → 401); „Als Postfach-Benutzer anmelden“ ist eine reine Web-Sitzungsfunktion; `SOGoSuperUsernames` ist laut Maintainern keine unterstützte Funktion (Issue #1388). Deshalb bietet die Oberfläche für Mailcow nur App-Passwörter an.

Später gegen eine echte Mailcow zu prüfen: Antwortformat der Mailbox-Liste mit Read-Only-Schlüssel, Fehlertexte (falscher Schlüssel, IP-Sperre, fail2ban), DAV mit „DAV“-App-Passwort inkl. Well-Known-Weiterleitungen und Discovery von `Calendar/personal` und `Contacts/personal`, Verhalten bei `active=2` und geteilten Postfächern.
