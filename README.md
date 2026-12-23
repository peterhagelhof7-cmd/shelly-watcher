# shelly-watcher

Findet **alle Shelly-Geräte im Netzwerk** (Gen1, Plus/Pro (Gen2), Gen3, Gen4, Wall Display, auch Akkugeräte) und zeigt Modell, **Firmware-Version**, **veraltete Firmware**, IP, MAC, WLAN-Signal und Online-Status zentral auf einer Weboberfläche an. Alles läuft in einem kleinen Docker-Container, gedacht für ein NAS wie die Synology DS415+.

- **Sparsam:** ein statisches Go-Binary in einem `scratch`-Image, **ca. 15 MB RAM**, ca. 8 MB Image
- **Keine Cloud nötig:** spricht die Geräte direkt im LAN an (lokale HTTP-API)
- **Persistenz:** bekannte Geräte bleiben gespeichert, auch wenn sie gerade offline sind oder schlafen

## Schnellstart

> **Vorher:** In [`docker-compose.yml`](docker-compose.yml) bei Bedarf `SHELLY_PASSWORD` (Passwort der Shellys) und `WEB_PASSWORD` (Schutz der Oberfläche) eintragen.
>
> **Synology mit dem Paket „Docker“ (z.B. DS415+):** Das geht ohne SSH, siehe [unten](#synology-mit-paket-docker-zb-ds415-dsm-7071--nur-über-die-weboberfläche).

```sh
docker compose up -d
```

Danach ist die Oberfläche unter `http://<NAS-IP>:8080` erreichbar. Der erste Scan läuft sofort und dauert für ein /24-Netz nur wenige Sekunden.

### Synology mit Paket „Docker“ (z.B. DS415+, DSM 7.0/7.1) – nur über die Weboberfläche

Das Docker-Paket kennt keine Compose-Projekte. Der Container wird deshalb über die **Aufgabenplanung** von DSM angelegt, ganz ohne SSH. Dieselbe Aufgabe hält ihn danach automatisch aktuell. Der Container erscheint anschließend ganz normal in der Docker-App (Start/Stopp, Protokoll).

> **Vor dem Ausführen ausfüllen:** Oben im Script stehen drei Werte. Solange dort `HIER_EINTRAGEN` steht, bricht das Script mit einer Meldung ab und legt nichts an.
>
> | Wert | Bedeutung |
> |---|---|
> | `SHELLY_PASSWORD` | Passwort deiner Shellys (Gen2+ nutzt immer den Benutzer `admin`). Sind keine geschützt: `''` |
> | `WEB_PASSWORD` | frei gewähltes Passwort für die Weboberfläche, Benutzer `admin`. Ohne Schutz: `''` |
> | `PORT` | Port der Weboberfläche, Standard `8080` |
>
> Die Passwörter bleiben in einfachen Anführungszeichen `'…'` und dürfen selbst kein `'` enthalten.

1. **Systemsteuerung → Aufgabenplanung → Erstellen → Geplante Aufgabe → Benutzerdefiniertes Script**
2. Reiter **Allgemein**: Name `shelly-watcher`, Benutzer **root**
3. Reiter **Zeitplan**: z.B. wöchentlich, Sonntag 04:00 (automatisches Update)
4. Reiter **Aufgabeneinstellungen** → *Benutzerdefiniertes Script*: das folgende Script einfügen und **die Werte oben ausfüllen**:

```sh
# shelly-watcher für die Synology-Aufgabenplanung (Benutzer: root).
# Legt den Container an bzw. aktualisiert ihn. Gefundene Geräte bleiben erhalten.

# ===== VOR DEM AUSFÜHREN AUSFÜLLEN ==========================================
# Passwort deiner Shellys. Sind keine passwortgeschützt: ''
SHELLY_PASSWORD='HIER_EINTRAGEN'
# Passwort für die Weboberfläche (Benutzer: admin). Ohne Schutz: ''
WEB_PASSWORD='HIER_EINTRAGEN'
# Port der Weboberfläche
PORT=8080
# Passwörter in einfachen Anführungszeichen lassen, sie dürfen selbst kein ' enthalten.
# ===========================================================================

IMAGE=ghcr.io/peterhagelhof7-cmd/shelly-watcher:latest
DOCKER=/usr/local/bin/docker

case "$SHELLY_PASSWORD$WEB_PASSWORD" in
*HIER_EINTRAGEN*)
	echo "ABBRUCH: Bitte zuerst oben SHELLY_PASSWORD und WEB_PASSWORD ausfüllen (oder '' für keins)."
	exit 1
	;;
esac

$DOCKER pull "$IMAGE" || exit 1
$DOCKER rm -f shelly-watcher >/dev/null 2>&1
$DOCKER run -d --name shelly-watcher \
	--network host --restart unless-stopped -m 64m \
	-e TZ=Europe/Berlin \
	-e LISTEN=":$PORT" \
	-e SHELLY_PASSWORD="$SHELLY_PASSWORD" \
	-e WEB_PASSWORD="$WEB_PASSWORD" \
	-v shelly-data:/data \
	"$IMAGE" || exit 1
echo "OK: shelly-watcher läuft, Oberfläche unter http://<NAS-IP>:$PORT"
```

5. Speichern, die Aufgabe markieren und **Ausführen** klicken. Nach etwa einer Minute ist die Oberfläche unter `http://<NAS-IP>:8080` erreichbar.

- **Ergebnis prüfen:** Aufgabe markieren → **Aktion → Ergebnis anzeigen**. Dort steht `OK: …` oder der Grund für einen Abbruch.
- **Passwörter später ändern:** Aufgabe bearbeiten, Werte anpassen, erneut **Ausführen**. Die gefundenen Geräte bleiben erhalten, weil sie im Volume `shelly-data` liegen.
- **Alte Image-Versionen** nach Updates lassen sich in der Docker-App unter *Image* löschen.
- Das Script liegt auch im Repo: [`synology/aufgabenplanung.sh`](synology/aufgabenplanung.sh).

<details>
<summary>Alternative per SSH mit docker-compose</summary>

> **Vorher:** In `docker-compose.yml` bei Bedarf `SHELLY_PASSWORD` und `WEB_PASSWORD` eintragen (die Zeilen sind dort auskommentiert).

```sh
sudo mkdir -p /volume1/docker/shelly-watcher && cd /volume1/docker/shelly-watcher
sudo curl -LO https://raw.githubusercontent.com/peterhagelhof7-cmd/shelly-watcher/main/docker-compose.yml
sudo vi docker-compose.yml
sudo docker-compose up -d
```

Update: `sudo docker-compose pull && sudo docker-compose up -d`

</details>

Die Meldung `Your kernel does not support swap limit capabilities` ist auf Synology normal und harmlos.

### Synology mit Container Manager (DSM 7.2)

**Container Manager → Projekt → Erstellen**, als Quelle „docker-compose.yml erstellen“ wählen und den Inhalt von [`docker-compose.yml`](docker-compose.yml) einfügen.

> **Wichtig: `network_mode: host`.** Nur damit sieht der Container das echte LAN und empfängt mDNS-/CoIoT-Multicast. Im Bridge-Modus funktioniert nur der Subnetz-Scan, und `SCAN_CIDRS` muss gesetzt werden.

Falls Port 8080 auf dem NAS belegt ist: `LISTEN: ":8090"` setzen.

## Oberfläche

**Übersicht:** alle Geräte mit Status, Modell, Firmware-Stand, IP und WLAN-Signal. Das Signal ist farbig markiert:

| Farbe | Signal | Bedeutung |
|---|---|---|
| grün | ab −67 dBm | gut |
| gelb | −68 bis −79 dBm | ausreichend |
| rot | −80 dBm und schwächer | schlecht, Verbindungsabbrüche wahrscheinlich |

Geräte am LAN-Kabel (Pro-Serie) zeigen „LAN“.

**Detailseite** (Klick auf den Gerätenamen): Schaltzustand und Messwerte aller Kanäle mit den im Gerät vergebenen Kanalnamen, also Leistung, Spannung, Strom, Energie, Temperatur, Luftfeuchte, Rollladenposition, Eingänge und bei 3-Phasen-Zählern jede Phase einzeln. Dazu Laufzeit, Firmware, WLAN und Shelly-Cloud-Status. Die Seite fragt ein erreichbares Gerät beim Öffnen live ab und aktualisiert sich alle 10 Sekunden. Bei schlafenden Akkugeräten erscheint der zuletzt gemeldete Stand. Die Messwerte stammen aus dem Status, den der minütliche Poll ohnehin liest, sie kosten also keine zusätzlichen Abfragen.

**Verlauf** (unten auf der Detailseite): Verbrauch, Einspeisung, Leistung, Temperatur, Luftfeuchte, Batterie, WLAN-Signal und Erreichbarkeit für 24 Stunden, 7 Tage, 30 Tage oder 12 Monate, jeweils auch als Tabelle und CSV.

**Energie:** Verbrauch und Einspeisung aller messenden Kanäle für heute, gestern, diesen und letzten Monat und dieses Jahr. Mehr dazu [unten](#verlauf-und-energie).

**Sicherungen:** Konfigurations-Sicherungen aller Shellys mit Versionen, Vergleich und Download. Mehr dazu [unten](#konfigurations-sicherung).

**Einstellungen:** Netze, Scan- und Abfrage-Intervall, mDNS/CoIoT, Shelly-Zugangsdaten, Gen1-Firmwareliste, WLAN-Farbgrenzen, Passwort der Oberfläche und ausführliches Log lassen sich direkt in der Oberfläche ändern. Änderungen gelten sofort, ohne Neustart. Die Umgebungsvariablen sind die Startwerte. In der Oberfläche geänderte Werte haben Vorrang, sind dort markiert und lassen sich einzeln zurücksetzen. Sie liegen in `/data/settings.json`. Das Web-Passwort wird nur als Hash gespeichert (PBKDF2-SHA256), das Shelly-Passwort im Klartext (Dateirechte 0600), weil es zum Anmelden an den Geräten gebraucht wird. Passwörter werden nie an den Browser zurückgegeben.

> **Web-Passwort vergessen?** Den Container einmal mit `SETTINGS_RESET=true` starten (im Aufgabenplanungs-Script eine Zeile `-e SETTINGS_RESET=true \` ergänzen und ausführen). Dann werden die Einstellungen aus der Oberfläche verworfen und es gelten wieder die Startwerte. Die Zeile danach wieder entfernen.

**Info:** Version, Link zum Projekt, Laufzeit und Speicherverbrauch.

**Shelly-Konto:** Mit welchem Konto ein Gerät verknüpft ist, gibt es über seine lokale Schnittstelle nicht preis. Angezeigt werden, ob die Cloud aktiviert und verbunden ist, und bei Gen2+ der Cloud-Server.

## Wie Geräte gefunden werden

| Weg | Findet | Hinweis |
|---|---|---|
| **Subnetz-Scan** (alle 15 min) | alle eingeschalteten Shellys | prüft Port 80 und fragt `/shelly` ab. Das ist die zuverlässigste Methode und funktioniert auch über VLAN-Grenzen per `SCAN_CIDRS` |
| **mDNS** (alle 5 min) | Gen1 (`_http._tcp`), Gen2+ (`_shelly._tcp`) | Anfrage von einem freien Port, kollidiert also nicht mit avahi auf der Synology |
| **CoIoT** (Port 5683/udp) | Gen1, auch **schlafende Akkugeräte** (H&T, Door/Window, Flood, Smoke, Button) | Gen1-Geräte senden ihren Status per Multicast. Beim Aufwachen werden sie sofort abgefragt |
| **Outbound WebSocket** `ws://<NAS-IP>:8080/ws` | Gen2+-**Akkugeräte** (Plus H&T, H&T Gen3, Plus Smoke, Flood Gen4 …) | im Gerät unter *Settings → Outbound WebSocket* eintragen. Das Gerät meldet sich bei jedem Aufwachen |
| **manuell** | einzelne IP | Eingabefeld in der Oberfläche |

Geräte werden über ihre **MAC-Adresse** geführt. Bekommt ein Shelly per DHCP eine neue IP, bleibt es derselbe Eintrag. Antwortet ein bekanntes Gerät nicht mehr unter seiner IP, startet sofort eine Neusuche, und es taucht nach wenigen Sekunden unter der neuen Adresse wieder auf.

Die Modellerkennung ist generisch: Jedes Gerät, das auf `/shelly` als Shelly antwortet, wird erfasst, auch Modelle, die es beim Schreiben dieses Programms noch nicht gab. Für lesbare Namen („Shelly Plus 1PM“ statt `SNSW-001P16EU`) gibt es eine Tabelle mit über 150 Modellen. Sie wird per `go generate` aus [aioshelly](https://github.com/home-assistant-libs/aioshelly) (Home Assistant, Apache-2.0) erzeugt. Unbekannte Codes werden mit dem `app`-Namen des Geräts angezeigt.

**Modell, MAC und Firmware-Version werden auch ohne Passwort gelesen.** `/shelly` ist bei allen Generationen frei zugänglich. Für Gerätename, WLAN-Signal, Laufzeit und die Update-Abfrage am Gerät wird bei passwortgeschützten Geräten `SHELLY_PASSWORD` benötigt (Gen1: Basic-Auth, Gen2+: Digest SHA-256).

## Veraltete Firmware

Ein Gerät gilt als **veraltet**, wenn seine Firmware älter ist als die neueste bekannte stabile Version für sein Modell. Die Referenz ist das Maximum aus drei Quellen:

1. **laut Gerät:** Das Shelly meldet selbst ein verfügbares Update (Gen1–Gen4). Dafür braucht das Gerät Internetzugang.
2. **laut Shelly-Firmwareliste:** Für Gen1 lädt der Container täglich die offizielle Liste von `api.shelly.cloud/files/firmware` (abschaltbar mit `FW_CHECK_ONLINE=false`). Das funktioniert auch für Shellys ohne Internet.
3. **Netzvergleich:** Ein anderes Gerät **desselben Modells** im Netz hat bereits eine neuere Version. Das funktioniert komplett offline, auch für Gen2+.

Beta-Versionen zählen nie als Referenz. In der Oberfläche gibt es dafür die Kachel bzw. den Filter „Firmware veraltet“, und die Modellübersicht zeigt pro Modell alle vorhandenen Firmware-Stände und markiert die veralteten.

## Automatische Firmware-Updates

Optional aktualisiert der Watcher alle Shellys automatisch auf die neueste **stabile** Firmware: **Einstellungen → Firmware → Automatisch aktualisieren**. Standardmäßig ist das aus.

- **Was installiert wird:** nur die stabile Version, die das Gerät selbst als verfügbar meldet, nie Beta. Gen1 bekommt `/ota?update=true`, Gen2+ `Shelly.Update` mit `stage: "stable"`.
- **Internetzugang nötig:** Das Gerät lädt die Firmware selbst vom Shelly-Server.
- **Zeitfenster:** Updates laufen nur im eingestellten Zeitfenster (Standard 3–5 Uhr), weil das Gerät dabei neu startet und angeschlossene Verbraucher kurz schalten können.
- **Ein Gerät nach dem anderen:** Erst wenn ein Gerät mit der neuen Version zurück ist, kommt das nächste.
- **Fehlschlag:** Meldet sich das Gerät nach 10 Minuten noch mit der alten Version, wird der Versuch als fehlgeschlagen vermerkt und bei diesem Gerät erst nach 24 h wiederholt.
- **Ausgelassen werden** Akkugeräte (sie schlafen), Geräte ohne gültiges Shelly-Passwort und Geräte, die auf ihrer Detailseite vom Auto-Update ausgenommen sind.
- **Detailseite:** Dort steht das Ergebnis des letzten Updates. Mit **Jetzt aktualisieren** lässt sich ein einzelnes Gerät sofort aktualisieren, auch außerhalb des Zeitfensters (mit Bestätigung per zweitem Klick).

## Konfigurations-Sicherung

Der Watcher liest täglich die Einstellungen jedes Shellys und legt eine neue Version an, **wenn sich etwas geändert hat**. Er liest nur, am Gerät wird nichts verändert. Unter **Sicherungen** lassen sich Versionen herunterladen, mit der vorherigen vergleichen und von Hand anstoßen.

- **Inhalt Gen1:** `/settings` und, falls vorhanden, `/settings/actions`.
- **Inhalt Gen2+:** Konfiguration aller Komponenten, virtuelle Komponenten, Zeitpläne, Webhooks, KVS und Skripte samt Quelltext. Ändert sich nur der KVS, wird die neueste Version aktualisiert statt eine neue anzulegen, weil Skripte dort oft laufend schreiben.
- **Akkugeräte** werden gesichert, sobald sie aufwachen (höchstens einmal täglich).
- **Gerät vergessen oder defekt:** Die Sicherungen bleiben, bis man sie auf der Seite löscht.
- **Kein automatisches Zurückspielen.** Die Dateien (JSON) dienen als Vorlage, um ein Gerät neu einzurichten.
- **Vertraulich behandeln:** Die Dateien können Zugangsdaten enthalten, z.B. in Webhook-Adressen, Skripten oder MQTT-Einstellungen. Sie liegen mit Dateirechten 0600 in `/data/backups`. Ist ein Shelly passwortgeschützt, gibt der Watcher seine Sicherung nur heraus, wenn auch die Weboberfläche ein Passwort hat.

## Verlauf und Energie

Die Werte stammen aus der Abfrage, die ohnehin minütlich läuft. Gespeichert werden Stunden- und Tageswerte in `/data/history`. Stundenwerte bleiben 365 Tage (einstellbar), Tageswerte dauerhaft.

- **Verbrauch** wird aus den Zählerständen der Geräte berechnet, nicht aus der Leistung geschätzt. Kurze Aussetzer verfälschen ihn deshalb nicht. War ein Gerät oder der Watcher länger aus, zählt der Verbrauch dieser Zeit zu dem Zeitpunkt, an dem das Gerät wieder abgefragt wurde.
- **Zurückgesetzte Zähler** werden erkannt und nicht als negativer Verbrauch gewertet. Startet ein Gerät neu, das seinen Zähler dabei verliert, fehlt der Verbrauch seit der letzten Abfrage.
- **Erfasst wird ab dem ersten Start** dieser Version, frühere Werte gibt es nicht.
- **Keine Gesamtsumme** über alle Geräte, denn ein Hauptzähler enthält die Geräte dahinter bereits.

## Konfiguration (Umgebungsvariablen)

Die meisten Werte lassen sich auch in der Oberfläche unter **Einstellungen** ändern (siehe oben). Die Umgebungsvariablen sind dann nur die Startwerte.

| Variable | Standard | Bedeutung |
|---|---|---|
| `LISTEN` | `:8080` | Adresse/Port der Weboberfläche |
| `SCAN_CIDRS` | *(automatisch)* | Netze/IPs zum Scannen, z.B. `192.168.1.0/24, 10.0.20.0/24` (max. /16). Leer = alle LAN-Schnittstellen; Netze größer als /22 werden automatisch auf das eigene /24 begrenzt |
| `SCAN_INTERVAL` | `15m` | Abstand der Subnetz-Scans |
| `SCAN_CONCURRENCY` | `32` | parallele Verbindungsversuche beim Scan |
| `POLL_INTERVAL` | `1m` | Abfrage bekannter Geräte (Online-Status, Firmware) |
| `OFFLINE_AFTER` | `3×POLL_INTERVAL+30s` | ab wann ein Gerät als offline gilt |
| `SLEEPY_OFFLINE_AFTER` | `26h` | dasselbe für Akkugeräte (zeigen bis dahin „schläft“) |
| `SHELLY_USER` | `admin` | Benutzer für Gen1 (Gen2+ nutzt immer `admin`) |
| `SHELLY_PASSWORD` / `SHELLY_PASSWORD_FILE` | – | Passwort der Shellys (gleiches Passwort für alle) |
| `WEB_USER` / `WEB_PASSWORD` / `WEB_PASSWORD_FILE` | `admin` / – | schützt die Weboberfläche per Basic-Auth (`/ws` und `/healthz` bleiben frei) |
| `MDNS` / `MDNS_INTERVAL` | `true` / `5m` | mDNS-Suche |
| `COIOT` | `true` | CoIoT-Empfang auf 5683/udp |
| `FW_CHECK_ONLINE` | `true` | Gen1-Firmwareliste von Shelly laden |
| `HTTP_TIMEOUT` | `4s` | Zeitlimit pro Geräteabfrage |
| `SKIP_IFACES` | `docker,br-,veth,…` | Schnittstellen-Präfixe, die bei der Netzerkennung ignoriert werden |
| `AUTO_UPDATE` | `false` | Firmware automatisch aktualisieren |
| `AUTO_UPDATE_FROM` / `AUTO_UPDATE_TO` | `3` / `5` | Zeitfenster dafür (volle Stunden, Ende exklusiv) |
| `BACKUP` | `true` | Konfiguration der Shellys täglich sichern |
| `BACKUP_KEEP` | `10` | Versionen je Gerät |
| `HISTORY` | `true` | Verlauf aufzeichnen |
| `HISTORY_DAYS` | `365` | Aufbewahrung der Stundenwerte in Tagen (31 bis 3650) |
| `API_KEY` / `API_KEY_FILE` | – | Schlüssel für `/api/v1/` (mindestens 16 Zeichen). Besser in der Oberfläche erzeugen |
| `API_ACTIONS` | `false` | API darf auch schalten |
| `WIFI_GOOD` / `WIFI_OK` | `-67` / `-79` | WLAN-Farbgrenzen in dBm (grün ab / gelb ab) |
| `SETTINGS_RESET` | `false` | `true` verwirft beim Start die Einstellungen aus der Oberfläche |
| `DATA_DIR` | `/data` | Speicherort von `devices.json`, `settings.json`, `backups/` und `history/` |
| `DEBUG` | `false` | ausführliches Log |

## API für andere Programme

Für home-central, Skripte und Ähnliches gibt es eine eigene Schnittstelle unter `/api/v1/`. Einrichten: **Einstellungen → API für andere Programme → Schlüssel erzeugen**. Der Schlüssel wird nur einmal angezeigt und bei jeder Anfrage im Header `X-API-Key` mitgeschickt. Das Web-Passwort ist dafür nicht nötig. Ohne Schlüssel ist die API aus.

**Lesen** geht mit jedem Schlüssel. **Aktionen** müssen zusätzlich mit „Aktionen erlauben“ freigegeben werden. Einstellungen und Inhalte der Sicherungen sind über die API nicht erreichbar.

| Methode | Pfad | |
|---|---|---|
| GET | `/api/v1/summary` | Anzahl der Geräte je Status, veraltete Firmware, Passwort- und Sicherungsprobleme |
| GET | `/api/v1/devices` | alle Geräte mit Schaltzuständen, Messwerten und möglichen Aktionen |
| GET | `/api/v1/devices/{mac}` | ein Gerät |
| GET | `/api/v1/devices/{mac}/history?range=24h` | Verlauf (`24h`, `7d`, `30d`, `12m`) |
| GET | `/api/v1/energy` | Verbrauch je Kanal |
| POST | `/api/v1/devices/{mac}/action` | Aktion ausführen |

Aktionen als JSON. Welche ein Kanal gerade beherrscht, steht in seinem Feld `actions`:

| `component` | `action` | weitere Felder |
|---|---|---|
| `switch:0` | `on`, `off`, `toggle` | `seconds`: danach zurückschalten |
| `light:0` (auch `rgb`, `rgbw`, `cct`, `rgbcct`) | `on`, `off`, `toggle`, `brightness` | `value`: 1 bis 100 % |
| `cover:0` | `open`, `close`, `stop`, `position` | `value`: 0 bis 100 % (nur kalibriert) |
| *(weglassen)* | `reboot`, `update`, `backup` | |

```sh
curl -H "X-API-Key: $KEY" http://<NAS-IP>:8080/api/v1/devices
curl -H "X-API-Key: $KEY" -d '{"component":"switch:0","action":"on","seconds":60}' \
  http://<NAS-IP>:8080/api/v1/devices/A8032AB12345/action
```

Antworten: `200` mit dem neuen Zustand, `202` Firmware-Update gestartet, `400` ungültige Anfrage, `401` Schlüssel falsch, `403` API oder Aktionen nicht freigegeben, `409` Gerät nicht bereit, `502` Gerät antwortet nicht. Bei passwortgeschützten Shellys sind Aktionen nur möglich, wenn auch die Weboberfläche ein Passwort hat. Messwerte sind so alt wie die letzte Abfrage (`values_at`). Die Verbindung ist unverschlüsseltes HTTP, also nur im eigenen Netz verwenden.

## Interne API der Oberfläche

Kann sich zwischen Versionen ändern. Für eigene Programme bitte `/api/v1/` verwenden.

| Methode | Pfad | |
|---|---|---|
| GET | `/api/devices` | alle Geräte als JSON (ohne Messwerte) |
| GET | `/api/devices/{mac}` | ein Gerät mit Schaltzuständen und Messwerten (fragt es live ab) |
| GET | `/api/devices.csv` | CSV-Export (Excel-tauglich, `;`-getrennt) |
| POST | `/api/scan` | Scan sofort starten |
| POST | `/api/probe` (`ip=…`) | einzelne IP abfragen und hinzufügen |
| DELETE | `/api/devices/{mac}` | Gerät vergessen |
| POST | `/api/devices/{mac}/update` | Firmware-Update sofort auslösen |
| PUT | `/api/devices/{mac}/autoupdate` (`{"enabled":bool}`) | Gerät vom Auto-Update ausnehmen bzw. wieder aufnehmen |
| PUT | `/api/devices/{mac}/name` (`{"name":"…"}`) | Gerätenamen auf dem Shelly setzen (leer = löschen) |
| GET | `/api/devices/{mac}/history?range=…` | Verlauf, mit `&format=csv` als CSV |
| GET | `/api/energy` | Verbrauch je Kanal |
| POST | `/api/devices/{mac}/backup` | Konfiguration jetzt sichern |
| GET | `/api/backups`, `/api/backups.zip` | Sicherungen auflisten / neueste aller Geräte herunterladen |
| GET | `/api/backups/{mac}/{id}`, `…/diff` | eine Sicherung / Vergleich mit der vorherigen |
| DELETE | `/api/backups/{mac}` | alle Sicherungen eines Geräts löschen |
| POST / DELETE | `/api/settings/apikey` | API-Schlüssel erzeugen / entfernen |
| GET / PUT | `/api/settings` | Einstellungen lesen / ändern |
| GET | `/api/info` | Version, Laufzeit, Speicher |
| GET | `/healthz` | Healthcheck |
| GET | `/ws` | Outbound-WebSocket-Endpunkt für Gen2+-Geräte |

## Grenzen

- **Shelly BLU** (Bluetooth) und **Shelly Wave** (Z-Wave) haben keine IP-Adresse und werden nicht erfasst.
- Für Gen2+ veröffentlicht Shelly keine Firmwareliste pro Modell. Dort stützt sich „veraltet“ auf die Meldung des Geräts und den Netzvergleich.
- Es wird ein gemeinsames Shelly-Passwort für alle Geräte unterstützt.
- Nur IPv4.

## Versionen und Images

| Image-Tag | Inhalt |
|---|---|
| `latest` | neueste freigegebene Version (empfohlen) |
| `1.0.0`, `1.0` | eine bestimmte Version |
| `edge` | aktueller Entwicklungsstand von `main`, ungetestet |

Versionshinweise: [Releases](https://github.com/peterhagelhof7-cmd/shelly-watcher/releases).

## Entwicklung

```sh
go test ./...
go run .                      # DATA_DIR=./data LISTEN=:8080 für lokal
go generate ./...             # Modelltabelle aus aioshelly aktualisieren
docker build -t shelly-watcher .
```

Entscheidungen und ihre Begründung stehen in [`docs/entscheidungen.md`](docs/entscheidungen.md).

## Lizenz

MIT. Die Modellnamen-Tabelle (`models_gen.go`) stammt aus [aioshelly](https://github.com/home-assistant-libs/aioshelly) (Apache-2.0). „Shelly“ ist eine Marke der Shelly Group. Dieses Projekt steht in keiner Verbindung zu ihr.
