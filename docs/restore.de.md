# Wiederherstellung (Restore)

English version: [restore.md](restore.md).

Eine Wiederherstellung schreibt archivierte Daten zurück auf einen CalDAV/CardDAV-Server. Sie ist die einzige Funktion, die auf einen DAV-Server schreibt, und deshalb bewusst eng begrenzt:

- **Nur für Admins.** Jede Restore-Seite und -Aktion antwortet Benutzern mit 403; die CLI braucht Datenbankzugriff.
- **Immer eine neue Sammlung.** Jeder Auftrag legt einen neuen Kalender bzw. ein neues Adressbuch `Restored-<JJJJ-MM-TT HHMM> <ursprünglicher Name>` an (Präfix: `ARCHIVER_RESTORE_PREFIX`) und schreibt hinein – nie in, über oder neben eine bestehende Sammlung.
- **Nie überschreiben, nie löschen, nie ändern.** Es gibt nur `MKCALENDAR`/erweitertes `MKCOL` auf eine URL, die noch nicht existierte, und `PUT` mit `If-None-Match: *`. Für `DELETE`, `PROPPATCH` oder ein unbedingtes `PUT` gibt es keinen Codepfad (der Typ `dav.Writer` hat keine solchen Methoden; Tests prüfen die gesendeten Anfragen exakt).
- **Eigener Schreib-Zugang.** Syncs benutzen weiter den Lesezugang; Wiederherstellungen den *Wiederherstellungs-Zugang* des Kontos.

## Was wiederhergestellt werden kann

Alles, was auch exportiert werden kann (derselbe Zeitpunkt-Resolver, `store.Snapshot`):

| Quelle | Gestartet über | Zeitpunkt |
|---|---|---|
| Ganze Sammlung | Sammlungsseite „Wiederherstellen …“, `--collection ID` | beliebiger Zeitpunkt `T` (Standard jetzt = aktueller archivierter Stand); „gelöschte einschließen“ nimmt zu `T` gelöschte Einträge mit |
| Ausgewählte Einträge | Checkboxen in der Eintragsliste einer Sammlung oder in den Suchergebnissen, „Ausgewählte wiederherstellen“; `--items ID,ID` | die zu `T` aktuelle Version (Standard jetzt); gelöschte Einträge zählen mit, weil sie ausdrücklich gewählt wurden. Kalendereinträge und Kontakte lassen sich nicht in einem Auftrag mischen. Höchstens 1000 Einträge. |
| Eine Version | Eintragsseite „Diese Version wiederherstellen“ bzw. pro Version im Verlauf; `--version ID` | genau diese Version |

Zeiten sind Archivzeiten (wann ein Sync einen Stand gesehen hat), siehe „Point-in-time semantics“ in [architecture.md](architecture.md). Das Formular zeigt den frühesten verlässlichen Zeitpunkt (Aufbewahrungsgrenze des Kontos); die Vorschau warnt, wenn `T` davor liegt.

## Ablauf

1. **Formular → Vorschau (Probelauf).** Die Vorschau berechnet den Plan, ohne den Server zu berühren: Anzahl pro Typ, gelöschte Einträge, Größe, UIDs, die sich im Plan wiederholen, Einträge mit Organisator/Teilnehmenden, Zielkonto und Name der Sammlung. Sie legt den Zeitpunkt fest („jetzt“ wird zum exakten Zeitpunkt), damit der gestartete Auftrag genau der Vorschau entspricht.
2. **Start.** Auftrag und Plan (eine Zeile pro Eintragsversion mit Ressourcenname) werden gespeichert (`restore_jobs`, `restore_job_items`) und protokolliert (`restore.create`). Der Hintergrund-Worker in `serve` übernimmt ihn (oder `archiver restore --wait` führt ihn im CLI-Prozess aus).
3. **Ausführung.** Der Runner nimmt die Advisory-Sperre des Auftrags (ein Prozess pro Auftrag), wartet auf einen Platz im Limit pro Server, das er mit den Syncs teilt, meldet sich mit dem Wiederherstellungs-Zugang des Zielkontos an, ermittelt die Home-Sets und
   - legt die Sammlung unterhalb des ersten Kalender- bzw. Adressbuch-Homes an: `MKCALENDAR` (Anzeigename, Beschreibung „Restored by caldav-carddav-archiver from `<Konto>/<Sammlung>` at `<T>` (job #N, `<Instanz>`)“, `supported-calendar-component-set` mit den vorhandenen Komponenten, z. B. VEVENT und VTODO) bzw. erweitertes `MKCOL` (RFC 5689, Ressourcentyp addressbook);
   - schreibt jeden Eintrag per `PUT` mit `If-None-Match: *` und `Content-Type: text/calendar` / `text/vcard`, `ARCHIVER_RESTORE_CONCURRENCY` (Standard 2) Anfragen parallel;
   - hält jedes Ergebnis fest (geschrieben / fehlgeschlagen mit HTTP-Status und Vorbedingung, ggf. neue UID).
4. **Abschluss.** Status `done`, `partial` (einige Einträge fehlgeschlagen), `failed` (Sammlung nicht angelegt oder nichts geschrieben) oder `canceled`; Audit `restore.finish`; Benachrichtigung „Wiederherstellung beendet“ / „… fehlgeschlagen“ (abonnierbar unter Einstellungen → Benachrichtigungen); Metriken `archiver_restore_jobs_total{status}`, `archiver_restore_items_total{result}` und Gauge `archiver_restore_jobs{status}`.
5. **Archiv.** Der nächste Sync des Zielkontos archiviert die neue Sammlung wie jede andere. Im Archiv trägt sie die Markierung „wiederhergestellt durch #N“ (Abgleich über die im Auftrag gespeicherte href); sonst wird sie nicht besonders behandelt. Die Auftragsseite verlinkt die Sammlung auf dem Server und, nach diesem Sync, im Archiv.

### URLs und Namen

Die URL der neuen Sammlung wird immer aus dem ermittelten Home-Set des Zielkontos und einem erzeugten Segment gebildet: Kleinbuchstaben a–z, Ziffern und `-` aus dem Namen plus ein zufälliger Anhang (`restored-2026-12-06-1012-arbeit-1a2b3c4d`). Benutzereingaben werden nie zur URL; der Anzeigename darf beliebigen Text enthalten (1–200 Zeichen, keine Steuerzeichen). Eine belegte URL (405) lässt den Auftrag fehlschlagen; nichts wird wiederverwendet. Ressourcennamen in der neuen Sammlung kommen aus dem Bereiniger des Exports (UID, sonst ursprünglicher Dateiname; kollisionsfrei `-2`, `-3`).

### Fortsetzen, Wiederholungen, Abbruch

- **Fortsetzen nach Absturz oder Neustart.** Bereits geschriebene Einträge werden nie erneut gesendet. Vor jedem `PUT` wird der Eintrag als `attempted` markiert (mit ggf. neuer UID). Beim Fortsetzen gilt ein `attempted`-Eintrag, der mit `412 Precondition Failed` (ohne andere Vorbedingung) beantwortet wird, als eigener früherer Schreibvorgang und damit als geschrieben. Wurde das Anlegen der Sammlung gesendet, ging aber das Ergebnis verloren, übernimmt der Auftrag die Sammlung nur, wenn ihre Beschreibung die Markierung `(job #N, <Instanz>)` trägt.
- **Wiederholungen.** Netzwerkfehler und `5xx` werden 3-mal mit Wartezeit wiederholt (2 s, 8 s, 32 s). `4xx` sind für den Eintrag endgültig – bis auf den UID-Ersatz unten.
- **Abbruch.** Ein wartender Auftrag wird sofort abgebrochen; ein laufender endet nach den gerade laufenden Anfragen. Bereits geschriebene Einträge bleiben auf dem Server (es wird nie gelöscht); der Rest gilt als übersprungen.

## Terminplanung (Einladungen)

Server mit CalDAV-Scheduling (RFC 6638) verschicken Einladungen oder Aktualisierungen, wenn der Organisator ein Objekt mit `ORGANIZER`/`ATTENDEE` speichert. Eine Wiederherstellung darf das nicht auslösen.

- `Schedule-Reply: F` (RFC 6638 §8.1) gilt nur für `DELETE` durch Teilnehmende und hilft bei `PUT` nicht; die Wiederherstellung sendet es nicht.
- **Standard („Keine Einladungen verschicken“, CLI-Standard):** Jedes `ORGANIZER` und `ATTENDEE` der Scheduling-Komponenten (VEVENT, VTODO, VJOURNAL, VFREEBUSY) erhält `SCHEDULE-AGENT=CLIENT` (RFC 6638 §7.1: der Client kümmert sich um die Terminplanung, der Server darf es nicht), vorhandene Parameter `SCHEDULE-AGENT`, `SCHEDULE-STATUS` und `SCHEDULE-FORCE-SEND` werden entfernt, eine `METHOD` auf Kalenderebene fällt weg. Organisator und Teilnehmende bleiben sichtbar. `ATTENDEE`s in `VALARM` (Empfänger von E-Mail-Erinnerungen) bleiben unverändert. Geänderte Zeilen werden bei 75 Oktetten umbrochen; alles andere bleibt byte-identisch.
- **„Terminplanung beibehalten“ (`--keep-scheduling`):** Die archivierten Daten werden unverändert geschrieben; der Server kann dann Einladungen verschicken. Die Vorschau warnt.
- Abwägung: Die wiederhergestellten Kopien bleiben mit `SCHEDULE-AGENT=CLIENT` markiert; auch spätere Änderungen daran in einem Client lösen keine serverseitige Terminplanung aus.

Geprüft mit Stalwart v1.2.3 (Integrationstest `TestStalwartRestore`): Ein Termin mit Organisator = Kontoinhaber und einer internen Teilnehmerin landet ohne den Parameter sofort in deren Kalender (serverseitige Zustellung); derselbe Termin, mit Standardeinstellung wiederhergestellt, stellt nichts zu. Externe Teilnehmende (iMIP-E-Mail) waren auf dem Testserver nicht beobachtbar (seine Ausgangswarteschlange blieb in beiden Fällen leer), iMIP entsteht aber im selben Scheduling-Schritt, den `SCHEDULE-AGENT=CLIENT` abschaltet.

## UIDs

- **Standard: UIDs behalten.** Lehnt der Server einen Eintrag ab, weil die UID schon existiert (`403`/`409` mit `CALDAV:no-uid-conflict` / `CARDDAV:no-uid-conflict` oder SOGos `409 „Event UID already in use“`), wird er noch einmal mit einer neuen zufälligen UID geschrieben; der Bericht nennt die neue UID. Wiederholte UIDs innerhalb eines Plans (z. B. ausgewählte Einträge aus zwei Sammlungen) markiert die Vorschau; sie bekommen beim Anlegen des Auftrags eine neue UID.
- **„Allen Einträgen neue UIDs geben“ (`--new-uids`):** Jeder Eintrag bekommt eine neue UID. Bei iCalendar wird die UID jeder Komponente der obersten Ebene einheitlich ersetzt, einschließlich aller Ausnahmen einer Serie (`RECURRENCE-ID`); UIDs in `VALARM` bleiben. Bei vCards wird die Zeile `UID` ersetzt.
- Stalwart prüft UIDs **pro Sammlung** (geprüft: dieselbe UID in einem anderen Kalender desselben Kontos wird angenommen); dieselben Daten zweimal wiederherzustellen – jedes Mal in eine neue Sammlung – braucht also keine neuen UIDs. Server, die pro Kalender-Home prüfen (RFC 4791 erlaubt beides), lösen den Ersatz aus.

## Wiederherstellungs-Zugang

Pro Konto auf der Admin-Kontoseite („Wiederherstellungs-Zugang (Schreibzugriff)“), getrennt vom Sync-Login:

- **App-Passwort:** eigener Login + Geheimnis (AES-256-GCM verschlüsselt, AAD `archive_accounts:<id>:restore_secret`, Teil von `rotate-key`, in der Oberfläche nur schreibbar, nie geloggt oder im Audit).
- **Dienstkonto:** das Dienstkonto des Servers, das als Benutzer handelt (Stalwart `user%svc`); nur bei Servern mit gespeichertem Dienstkonto.

„Schreibzugriff testen“ ermittelt die Home-Sets und liest `DAV:current-user-privilege-set` (RFC 3744), ohne etwas anzulegen; pro Home wird gemeldet, ob `bind`/`write`/`all` gewährt ist. **Stalwart meldet `all` auch für einen Login ohne die Berechtigungen `davCalMkCol`/`davCalPut`**, ein bestandener Test ist dort also keine Garantie; die Wiederherstellung scheitert dann sauber (`MKCALENDAR` 403, nichts angelegt). Das Ergebnis heißt deshalb **„Server meldet Schreibrecht (nicht garantiert)“**. Eine echte Probe müsste eine Sammlung anlegen und könnte sie nicht wieder entfernen (die Wiederherstellung sendet nie `DELETE`), darum gibt es keine.

CLI (Geheimnisse nur per verdeckter Eingabe, stdin oder `--secret-file`, nie als Flag; jede Aktion wird mit Akteur `cli` protokolliert):

```sh
archiver account restore-credential set --id 7 [--mode app_password|service_account] [--username U] [--secret-file F]
archiver account restore-credential test --id 7
archiver account restore-credential clear --id 7
```

**Zielkonto.** Standardmäßig das Quellkonto; jedes andere archivierte Konto kann gewählt werden (dessen Wiederherstellungs-Zugang wird benutzt), z. B. um den Kalender einer ausgeschiedenen Person in das Konto einer Kollegin zurückzuholen.

## Anbieter

| | Stalwart v1.2.3 (getestet) | mailcow 2026-11b / SOGo 5.12.13 (getestet) |
|---|---|---|
| Kalender anlegen | `MKCALENDAR` → 201; bestehende URL → 405 | `MKCALENDAR` → 201 (Anzeigename und Beschreibung bleiben); bestehende URL → 405 |
| Komponenten | wie angefordert | ignoriert: jeder Kalender nimmt VEVENT, VTODO (und VFREEBUSY), gemischte Kalender werden nie aufgeteilt |
| Adressbuch anlegen | erweitertes `MKCOL` → 201 | erweitertes `MKCOL` → 201, Anzeigename und `addressbook-description` werden aber **verworfen** (angezeigt wird das URL-Segment) |
| Bedingtes `PUT` | `If-None-Match: *` wird beachtet (412) | **ignoriert**: ein zweites `PUT` auf eine bestehende Adresse antwortet 204 und überschreibt |
| Doppelte UID | 403 `no-uid-conflict`, pro Sammlung | teils 409 „Event UID already in use.“, teils angenommen (zwei Objekte mit einer UID) |
| Ungültige Daten | 412 `valid-calendar-object-resource` | 404 „the requested object could not be found!“ |
| Terminplanung | serverseitig, unterdrückt durch `SCHEDULE-AGENT=CLIENT` | `SCHEDULE-AGENT=CLIENT` unterdrückt die Mail, aber **nicht** die Kopie in Kalendern interner Teilnehmender (siehe unten) |
| Schreib-Login | App-Passwort oder Dienstkonto `user%svc` mit `impersonate` | App-Passwort des Postfachs mit DAV-Zugriff (ein Dienstkonto gibt es bei mailcow nicht) |

Gemischte Kalender: Die Wiederherstellung legt einen Kalender mit den vorhandenen Komponenten an (VEVENT, VTODO, VJOURNAL). Beide getesteten Server akzeptieren gemischte Komponenten. Ein Server, der nur einen Komponententyp pro Kalender erlaubt, antwortet mit `403` und `CALDAV:supported-calendar-component` (RFC 4791 §5.3.2.1), entweder auf das `MKCALENDAR` mit mehreren Komponenten oder auf den `PUT` eines `VTODO` in einen nur für Termine angelegten Kalender. Der Auftrag **teilt dann auf**: Der Hauptkalender behält die primäre Komponente (VEVENT, falls vorhanden), jede weitere Komponente bekommt einen zusätzlichen neuen Kalender `<Name> (Aufgaben)` / `<Name> (Journal)` (Zusatz in der Instanzsprache aus *Einstellungen → Benachrichtigungen*) mit dem URL-Segment `<Segment>-todo` / `-journal`. Es gelten dieselben Regeln (neue Sammlung, nur bedingte `PUT`s, Auftragsmarke in der Beschreibung). Die Aufteilung wird vor dem Anlegen am Auftrag gespeichert; ein fortgesetzter Auftrag übernimmt den Kalender und schreibt die restlichen Einträge wieder dorthin. Auftragsseite, `archiver restore status` und der Audit-Eintrag `restore.finish` nennen die zusätzlichen Kalender; nach der nächsten Synchronisierung sind beide als „wiederhergestellt durch Auftrag #N“ markiert. Getestet mit einem Testserver in beiden Varianten (`davtest` `OneComponent`, `FirstComponentOnly`).

Lehnt ein Server das Anlegen von Sammlungen ab (403, 405, 501), scheitert der Auftrag mit Status und Hinweis; es gibt keinen Rückfall auf bestehende Sammlungen.

### Besonderheiten von SOGo (mailcow)

Geprüft gegen mailcow-dockerized 2026-11b mit SOGo 5.12.13 (`make test-mailcow`, `internal/restore/mailcow_integration_test.go`):

- **Kein Überschreiben trotz ignoriertem `If-None-Match`.** Die Wiederherstellung schreibt nur in Sammlungen, die sie im selben Auftrag angelegt hat (eine belegte URL wird nie wiederverwendet), und gibt jedem Eintrag einen eindeutigen Namen. Ein `PUT` kann also höchstens den eigenen früheren Schreibvorgang mit denselben Bytes noch einmal treffen (Wiederholung nach 5xx oder Fortsetzen eines unterbrochenen Auftrags). Bestehende Daten sind nie das Ziel.
- **Fortsetzen.** Ein Auftrag, der seine Sammlung schon gespeichert hat, übernimmt sie aus dem Auftrag; die Marke in der Beschreibung (bei Adressbüchern von SOGo verworfen) braucht es nur, wenn schon die Antwort auf das Anlegen verloren ging. In diesem seltenen Fall scheitert ein Adressbuch-Auftrag mit „existiert bereits“, und die halb angelegte Sammlung bleibt (in SOGo unter dem URL-Segment sichtbar).
- **Terminplanung.** SOGo ignoriert `SCHEDULE-AGENT=CLIENT` bei internen Teilnehmenden: Ein in das Konto des Organisators wiederhergestellter Termin wurde im Kalender der Teilnehmerin angelegt bzw. hat **ihre vorhandene Kopie mit derselben UID überschrieben** (ohne Mail). Ohne `ORGANIZER` plant SOGo nichts (keine Kopie, keine Mail). Deshalb benennt „Keine Einladungen verschicken“ bei Wiederherstellungen in SOGo-Sammlungen (`/SOGo/dav/`) zusätzlich `ORGANIZER` in `X-ARCHIVER-ORGANIZER` um (Wert und Parameter bleiben). Der wiederhergestellte Termin zeigt in Clients dann keinen Organisator; Archiv und Exporte behalten das Original. Unverändert gespeichert, hat ein Termin, bei dem das Konto nur Teilnehmer und `ORGANIZER` ein anderes internes Postfach ist, eine Mail an diesen Organisator ausgelöst; Termine ohne `ORGANIZER` haben in keinem getesteten Fall eine Mail oder Kalenderänderung ausgelöst.
- **Doppelte UIDs.** SOGo lehnt ein zweites Objekt mit derselben UID nicht zuverlässig ab; Einträge, die eine UID im Plan wiederholen, bekommen ihre neue UID daher schon beim Anlegen des Auftrags (nicht erst bei einem Serverkonflikt).
- **Namen.** Wiederhergestellte Kalender zeigen den Namen des Auftrags, wiederhergestellte Adressbücher das URL-Segment (`restored-<Datum>-<Name>-<ID>`).
- Serien mit Ausnahmen (`RECURRENCE-ID`), Aufgaben im selben Kalender, Umlaute und ein 300-KiB-Kontaktfoto wurden wiederhergestellt und zurückgelesen; Einträge und ETags der Originalsammlung waren danach unverändert.

## Fehlerbehebung

| Symptom | Ursache / Abhilfe |
|---|---|
| Vorschau: „Das Zielkonto hat keinen Wiederherstellungs-Zugang“ | Auf der Kontoseite einrichten; „Schreibzugriff testen“. |
| Auftrag fehlgeschlagen: `MKCALENDAR …: status 403 … missing permission` | Der Login darf keine Sammlungen anlegen (Stalwart: `davCalMkCol`/`davCardMkCol`; Mailcow: App-Passwort ohne DAV-Schreibrecht). Es wurde nichts angelegt. |
| Auftrag fehlgeschlagen: Status 401 | Falsches oder widerrufenes Geheimnis. |
| Auftrag fehlgeschlagen: 501/405 „does not support creating collections“ | Der Server kann per DAV keine Sammlungen anlegen; stattdessen Export + Import in einem Client. |
| Einträge mit 412 `valid-calendar-object-resource` / 403 `valid-calendar-data` | Der Server lehnt die archivierten Daten ab (z. B. kaputte Objekte eines alten Clients). Die Rohversion kann auf der Eintragsseite heruntergeladen werden. |
| Einträge mit 507 / `max-resource-size` | Kontingent oder Größenlimit auf dem Server. |
| Auftrag bleibt „Wartend“ | Kein `archiver serve` läuft; `archiver restore status --job N` prüfen oder mit `--wait` starten. |
| Laufender Auftrag nach Neustart | Er wird automatisch fortgesetzt (geschriebene Einträge werden nicht wiederholt). |

## CLI

```sh
archiver restore --collection 12 --at 2026-12-01T09:00:00+01:00 [--include-deleted] [--target-account 7] [--name "…"] [--new-uids] [--keep-scheduling] [--dry-run] [--wait]
archiver restore --items 101,102,103 --wait
archiver restore --version 4711 --dry-run
archiver restore status --job 3
archiver restore cancel --job 3
```

Audit-Akteur `cli` (Anlegen, Abbruch); der Runner protokolliert Start/Ende als `restore`.

## Quellen der Recherche

Siehe [restore.md – Research sources](restore.md#research-sources).
