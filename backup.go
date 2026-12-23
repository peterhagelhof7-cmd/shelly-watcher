package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Konfigurations-Backup: liest die Einstellungen der Shellys (nur lesend) und
// legt sie unter DATA_DIR/backups/<MAC>/<Zeitpunkt>.json ab. Eine neue Datei
// entsteht nur, wenn sich die Konfiguration wirklich geändert hat. Beim
// "Vergessen" eines Geräts bleiben die Sicherungen erhalten, denn gebraucht
// werden sie gerade dann, wenn ein Gerät ersetzt wird.

const (
	backupEvery   = 24 * time.Hour
	backupRetry   = time.Hour
	backupTimeout = 2 * time.Minute
	backupIDFmt   = "20060102-150405"
	scriptChunk   = 1024
	maxPages      = 200 // Schutz vor Endlosschleifen beim Blättern
	maxDiff       = 300
)

var (
	reMAC      = regexp.MustCompile(`^[0-9A-F]{12}$`)
	reBackupID = regexp.MustCompile(`^\d{8}-\d{6}$`)

	errBackupBusy = errors.New("dieses Gerät wird gerade gesichert")
)

// BackupInfo ist das Ergebnis der letzten Prüfung eines Geräts.
type BackupInfo struct {
	At      time.Time `json:"at"`              // letzter Versuch
	OK      time.Time `json:"ok"`              // letzte erfolgreiche Prüfung
	Changed time.Time `json:"changed"`         // letzte neue Sicherung
	Err     string    `json:"error,omitempty"` // Fehler des letzten Versuchs
}

// BackupFile ist eine gespeicherte Sicherung.
type BackupFile struct {
	Format  int                        `json:"format"`
	MAC     string                     `json:"mac"`
	ID      string                     `json:"id,omitempty"`
	Name    string                     `json:"name,omitempty"`
	Model   string                     `json:"model"`
	App     string                     `json:"app,omitempty"`
	Gen     int                        `json:"gen"`
	FW      string                     `json:"fw_version"`
	Auth    bool                       `json:"auth_enabled"`
	Created time.Time                  `json:"created"`
	Notes   []string                   `json:"notes,omitempty"` // was nicht gelesen werden konnte
	Parts   map[string]json.RawMessage `json:"parts"`
}

type Backups struct {
	cfg *Runtime
	st  *Store
	pr  *Prober
	dir string // leer = keine Persistenz, Backup aus

	mu   sync.Mutex
	busy map[string]bool
	fmu  sync.Mutex // Dateizugriffe
	now  func() time.Time
}

func newBackups(cfg *Runtime, st *Store, pr *Prober) *Backups {
	b := &Backups{cfg: cfg, st: st, pr: pr, busy: map[string]bool{}, now: time.Now}
	if d := cfg.Get().DataDir; d != "" {
		b.dir = filepath.Join(d, "backups")
	}
	return b
}

func (b *Backups) run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// Ein Gerät je Durchlauf genügt und verteilt die Last.
		for _, d := range b.st.list() {
			if !d.Sleepy && b.due(&d) {
				_ = b.backup(ctx, d)
				break
			}
		}
	}
}

// awake wird aufgerufen, sobald ein Akkugerät erreichbar ist. Es schläft nach
// wenigen Sekunden wieder ein, also sofort sichern, falls es fällig ist.
func (b *Backups) awake(ctx context.Context, mac string) {
	if d, ok := b.st.get(mac); ok && d.Sleepy && b.due(&d) {
		go func() { _ = b.backup(ctx, d) }()
	}
}

func (b *Backups) due(d *Device) bool {
	if b.dir == "" || !b.cfg.Get().Backup || !canRead(d) {
		return false
	}
	if u := d.LastUpdate; u != nil && u.State == "running" && b.now().Sub(u.At) < 15*time.Minute {
		return false // startet gleich neu
	}
	i := d.Backup
	switch {
	case i == nil:
		return true
	case i.Err != "":
		return b.now().Sub(i.At) >= backupRetry
	default:
		return b.now().Sub(i.OK) >= backupEvery
	}
}

func canRead(d *Device) bool {
	return d.Status == "online" && d.IP != "" && (d.AuthStatus == "ok" || d.AuthStatus == "none")
}

// backup liest die Konfiguration und speichert sie, wenn sie neu ist.
func (b *Backups) backup(ctx context.Context, d Device) error {
	b.mu.Lock()
	if b.busy[d.MAC] {
		b.mu.Unlock()
		return errBackupBusy
	}
	b.busy[d.MAC] = true
	b.mu.Unlock()
	defer func() { b.mu.Lock(); delete(b.busy, d.MAC); b.mu.Unlock() }()

	ctx, cancel := context.WithTimeout(ctx, backupTimeout)
	defer cancel()
	info := BackupInfo{At: b.now()}
	if d.Backup != nil {
		info.OK, info.Changed = d.Backup.OK, d.Backup.Changed
	}
	last := b.newest(d.MAC)
	f, err := b.pr.readBackup(ctx, d, last)
	changed := false
	if err == nil {
		changed, err = b.store(f, last)
	}
	if err != nil {
		info.Err = err.Error()
		log.Printf("Backup %s (%s): %v", d.MAC, d.IP, err)
	} else {
		info.OK = info.At
		if raw := f.Parts["config"]; raw != nil {
			names, _, _ := gen2Config(raw)
			b.st.setNames(d.MAC, names)
		}
		if changed {
			info.Changed = info.At
			log.Printf("Backup %s (%s): neue Sicherung", d.MAC, d.IP)
		}
	}
	b.st.setBackup(d.MAC, info)
	return err
}

func (s *Store) setBackup(mac string, info BackupInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.devs[normMAC(mac)]; ok {
		d.Backup = &info
		s.dirty = true
	}
}

// setNames übernimmt Kanalnamen aus der Konfiguration. Der Poll liefert sie
// bei Gen2+ nicht mit; Energieseite und API sollen sie trotzdem kennen.
func (s *Store) setNames(mac string, names map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devs[normMAC(mac)]
	if !ok || d.Detail == nil || len(names) == 0 {
		return
	}
	dc := *d.Detail // Kopie: get() gibt den alten Stand evtl. gerade weiter
	dc.Components = slices.Clone(dc.Components)
	applyNames(&dc, names)
	d.Detail = &dc
	s.dirty = true
}

// ---- Lesen vom Gerät ----

func (p *Prober) readBackup(ctx context.Context, d Device, last *BackupFile) (*BackupFile, error) {
	var si shellyInfo
	if err := p.get(ctx, d.IP, "/shelly", authNone, &si); err != nil {
		return nil, err
	}
	if normMAC(si.MAC) != d.MAC {
		return nil, errOtherDevice
	}
	f := &BackupFile{Format: 1, MAC: d.MAC, ID: d.ID, Name: d.Name, Model: d.Model, App: d.App, Gen: d.Gen,
		Parts: map[string]json.RawMessage{}}
	put := func(part string, v any) error {
		raw, err := json.Marshal(v)
		f.Parts[part] = raw
		return err
	}
	// optional behandelt Teile, die nicht jedes Gerät kennt. Lehnt das Gerät
	// den Aufruf ab, fehlt der Teil. War er in der letzten Sicherung noch
	// enthalten, gilt das als Fehler: sonst sähe eine Störung wie eine
	// Änderung aus.
	optional := func(part string, v any, err error) error {
		if err == nil {
			return put(part, v)
		}
		var se statusErr
		if !errors.As(err, &se) {
			return fmt.Errorf("%s: %w", part, err)
		}
		if se != http.StatusNotFound {
			if last != nil && last.Parts[part] != nil {
				return fmt.Errorf("%s: %w", part, err)
			}
			f.Notes = append(f.Notes, part+": nicht lesbar ("+err.Error()+")")
		}
		return nil
	}

	if d.Gen < 2 {
		f.FW, f.Auth = gen1Version(si.FW), si.Auth
		var set, act json.RawMessage
		if err := p.get(ctx, d.IP, "/settings", authBasic, &set); err != nil {
			return nil, err
		}
		f.Parts["settings"] = set
		err := p.get(ctx, d.IP, "/settings/actions", authBasic, &act)
		if err := optional("actions", act, err); err != nil {
			return nil, err
		}
		return f, nil
	}

	f.FW, f.Auth = si.Ver, si.AuthEn
	var cfg json.RawMessage
	if err := p.get(ctx, d.IP, "/rpc/Shelly.GetConfig", authDigest, &cfg); err != nil {
		return nil, err
	}
	f.Parts["config"] = cfg
	comps, err := p.dynamicComponents(ctx, d.IP)
	if err := optional("components", comps, err); err != nil {
		return nil, err
	}
	for part, method := range map[string]string{"schedules": "Schedule.List", "webhooks": "Webhook.List"} {
		var raw json.RawMessage
		err := p.get(ctx, d.IP, "/rpc/"+method, authDigest, &raw)
		if err := optional(part, raw, err); err != nil {
			return nil, err
		}
	}
	kvs, err := p.kvs(ctx, d.IP)
	if err := optional("kvs", kvs, err); err != nil {
		return nil, err
	}
	scripts, err := p.scripts(ctx, d.IP)
	if err := optional("scripts", scripts, err); err != nil {
		return nil, err
	}
	return f, nil
}

// dynamicComponents liest virtuelle Komponenten und BLU-Geräte.
func (p *Prober) dynamicComponents(ctx context.Context, ip string) ([]map[string]json.RawMessage, error) {
	out := []map[string]json.RawMessage{}
	for range maxPages {
		var r struct {
			Components []map[string]json.RawMessage `json:"components"`
			Total      int                          `json:"total"`
		}
		q := fmt.Sprintf("/rpc/Shelly.GetComponents?offset=%d&dynamic_only=true&include=%s", len(out), url.QueryEscape(`["config"]`))
		if err := p.get(ctx, ip, q, authDigest, &r); err != nil {
			return nil, err
		}
		for _, c := range r.Components {
			delete(c, "status")
			out = append(out, c)
		}
		if len(out) >= r.Total {
			return out, nil
		}
		if len(r.Components) == 0 {
			break
		}
	}
	return nil, errors.New("Liste unvollständig")
}

// kvs liest den Schlüssel-Wert-Speicher. Je nach Firmware ist items ein
// Objekt (Schlüssel -> Eintrag) oder eine Liste mit "key".
func (p *Prober) kvs(ctx context.Context, ip string) (map[string]json.RawMessage, error) {
	type item struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	out := map[string]json.RawMessage{}
	offset := 0
	for range maxPages {
		var r struct {
			Items json.RawMessage `json:"items"`
			Total int             `json:"total"`
		}
		path := "/rpc/KVS.GetMany"
		if offset > 0 {
			path += "?offset=" + strconv.Itoa(offset)
		}
		if err := p.get(ctx, ip, path, authDigest, &r); err != nil {
			return nil, err
		}
		if len(r.Items) == 0 && r.Total == 0 {
			return out, nil
		}
		n := 0
		var list []item
		if json.Unmarshal(r.Items, &list) == nil {
			for _, i := range list {
				out[i.Key] = i.Value
			}
			n = len(list)
		} else {
			var m map[string]item
			if err := json.Unmarshal(r.Items, &m); err != nil {
				return nil, errors.New("unerwartetes Format")
			}
			for k, i := range m {
				out[k] = i.Value
			}
			n = len(m)
		}
		offset += n
		if offset >= r.Total {
			return out, nil
		}
		if n == 0 {
			break
		}
	}
	return nil, errors.New("Liste unvollständig")
}

type scriptBackup struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Enable bool   `json:"enable"`
	Code   string `json:"code"`
}

func (p *Prober) scripts(ctx context.Context, ip string) ([]scriptBackup, error) {
	var l struct {
		Scripts []scriptBackup `json:"scripts"`
	}
	if err := p.get(ctx, ip, "/rpc/Script.List", authDigest, &l); err != nil {
		return nil, err
	}
	for i := range l.Scripts {
		code, err := p.scriptCode(ctx, ip, l.Scripts[i].ID)
		if err != nil {
			// kein statusErr: ein halb gelesenes Skript darf nie als
			// "Gerät kennt keine Skripte" durchgehen
			return nil, fmt.Errorf("Skript %d nicht lesbar: %v", l.Scripts[i].ID, err)
		}
		l.Scripts[i].Code = code
	}
	if l.Scripts == nil {
		l.Scripts = []scriptBackup{}
	}
	return l.Scripts, nil
}

func (p *Prober) scriptCode(ctx context.Context, ip string, id int) (string, error) {
	var sb strings.Builder
	for range maxPages {
		var r struct {
			Data string `json:"data"`
			Left int    `json:"left"`
		}
		path := fmt.Sprintf("/rpc/Script.GetCode?id=%d&offset=%d&len=%d", id, sb.Len(), scriptChunk)
		if err := p.get(ctx, ip, path, authDigest, &r); err != nil {
			return "", err
		}
		if r.Left <= 0 {
			sb.WriteString(r.Data)
			return sb.String(), nil
		}
		// Der Offset zählt Bytes. Ein am Blockende zerschnittenes
		// UTF-8-Zeichen kommt als U+FFFD an: weglassen, der nächste Block
		// beginnt dann genau vor diesem Zeichen.
		d := strings.TrimRight(r.Data, "\uFFFD")
		if d == "" {
			return "", errors.New("leerer Block")
		}
		sb.WriteString(d)
	}
	return "", errors.New("Skript zu groß")
}

// ---- Vergleich ----

// Felder, die sich ohne Zutun des Nutzers ändern. Sie werden gesichert, lösen
// aber keine neue Sicherung aus und erscheinen nicht im Vergleich.
var (
	volatileGen1 = map[string]bool{
		"time": true, "unixtime": true, "fw": true, "tz_utc_offset": true, "tz_dst": true,
		"ison": true, "has_timer": true, "timer_started": true, "timer_duration": true, "timer_remaining": true,
		"overpower": true, "is_valid": true, "power": true, "state": true, "safety_switch": true,
	}
	volatileGen1Light = map[string]bool{
		"red": true, "green": true, "blue": true, "white": true, "gain": true, "temp": true, "brightness": true, "effect": true,
	}
	volatileGen2 = map[string]bool{"cfg_rev": true, "fw_id": true, "rev": true, "etag": true}
)

// flat zerlegt eine Sicherung in Pfad -> Wert, ohne flüchtige Felder.
func (f *BackupFile) flat(withKVS bool) map[string]any {
	out := map[string]any{}
	for part, raw := range f.Parts {
		if part == "kvs" && !withKVS {
			continue
		}
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			continue
		}
		// In KVS und Skripten stehen Namen des Nutzers, dort nichts ausfiltern.
		user := part == "kvs" || part == "scripts"
		flattenAny(part, v, func(path, key string) bool {
			switch {
			case user:
				return false
			case f.Gen >= 2:
				return volatileGen2[key]
			case part != "settings":
				return false
			}
			return volatileGen1[key] || strings.HasPrefix(path, "settings.lights[") && volatileGen1Light[key]
		}, out)
	}
	return out
}

func flattenAny(path string, v any, skip func(path, key string) bool, out map[string]any) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			out[path] = "{}"
		}
		for k, c := range x {
			if !skip(path, k) {
				flattenAny(path+"."+k, c, skip, out)
			}
		}
	case []any:
		if len(x) == 0 {
			out[path] = "[]"
		}
		for i, c := range x {
			// Listen mit Kennung über diese vergleichen, sonst verschiebt ein
			// gelöschter Eintrag alle folgenden.
			label := strconv.Itoa(i)
			if m, ok := c.(map[string]any); ok {
				if id, ok := m["id"]; ok {
					label = "id=" + fmt.Sprint(id)
				} else if k, ok := m["key"].(string); ok {
					label = k
				}
			}
			flattenAny(path+"["+label+"]", c, skip, out)
		}
	default:
		out[path] = v
	}
}

type diffEntry struct {
	Path string `json:"path"`
	Old  string `json:"old"`
	New  string `json:"new"`
	Kind string `json:"kind"` // neu | entfernt | geändert
}

func diffBackups(old, nu *BackupFile) []diffEntry {
	a, b := old.flat(true), nu.flat(true)
	out := []diffEntry{}
	for k, v := range b {
		if o, ok := a[k]; !ok {
			out = append(out, diffEntry{k, "", diffText(v), "neu"})
		} else if !reflect.DeepEqual(o, v) {
			out = append(out, diffEntry{k, diffText(o), diffText(v), "geändert"})
		}
	}
	for k, v := range a {
		if _, ok := b[k]; !ok {
			out = append(out, diffEntry{k, diffText(v), "", "entfernt"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func diffText(v any) string {
	if v == nil {
		return "null"
	}
	s := fmt.Sprint(v)
	if r := []rune(s); len(r) > 200 {
		return fmt.Sprintf("%s … (%d Zeichen, %d Zeilen)", string(r[:200]), len(r), strings.Count(s, "\n")+1)
	}
	return s
}

// ---- Ablage ----

func (b *Backups) path(mac, id string) string { return filepath.Join(b.dir, mac, id+".json") }

// versions liefert die Sicherungen eines Geräts, neueste zuerst.
func (b *Backups) versions(mac string) []string {
	var ids []string
	entries, _ := os.ReadDir(filepath.Join(b.dir, mac))
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok && reBackupID.MatchString(id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	return ids
}

func (b *Backups) load(mac, id string) (*BackupFile, error) {
	raw, err := os.ReadFile(b.path(mac, id))
	if err != nil {
		return nil, err
	}
	var f BackupFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// newest liefert die neueste lesbare Sicherung oder nil.
func (b *Backups) newest(mac string) *BackupFile {
	b.fmu.Lock()
	defer b.fmu.Unlock()
	for _, id := range b.versions(mac) {
		if f, err := b.load(mac, id); err == nil {
			return f
		}
	}
	return nil
}

// store legt f als neue Version ab, wenn sich gegenüber last etwas geändert
// hat. Hat sich nur der KVS geändert (Skripte schreiben dort oft laufend),
// wird die neueste Version ersetzt, damit solche Werte nicht den Verlauf füllen.
func (b *Backups) store(f, last *BackupFile) (bool, error) {
	if b.dir == "" {
		return false, errors.New("DATA_DIR ist nicht beschreibbar")
	}
	f.Created = b.now().UTC().Truncate(time.Second)
	changed := last == nil || !reflect.DeepEqual(f.flat(false), last.flat(false))
	if !changed && reflect.DeepEqual(f.flat(true), last.flat(true)) {
		return false, nil
	}
	b.fmu.Lock()
	defer b.fmu.Unlock()
	dir := filepath.Join(b.dir, f.MAC)
	// 0700/0600: die Konfiguration kann Zugangsdaten enthalten
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	if !changed {
		f.Created = last.Created
	} else {
		for { // nie eine vorhandene Sicherung überschreiben
			if _, err := os.Stat(b.path(f.MAC, f.Created.Format(backupIDFmt))); os.IsNotExist(err) {
				break
			}
			f.Created = f.Created.Add(time.Second)
		}
	}
	raw, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return false, err
	}
	if err := writeAtomic(b.path(f.MAC, f.Created.Format(backupIDFmt)), raw, 0o600); err != nil {
		return false, err
	}
	if keep := b.cfg.Get().BackupKeep; changed && keep > 0 {
		if ids := b.versions(f.MAC); len(ids) > keep {
			for _, id := range ids[keep:] {
				_ = os.Remove(b.path(f.MAC, id))
			}
		}
	}
	return changed, nil
}

func writeAtomic(path string, b []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---- Web ----

type backupVersion struct {
	ID   string    `json:"id"`
	At   time.Time `json:"at"`
	Size int64     `json:"size"`
}

type backupDevice struct {
	MAC      string          `json:"mac"`
	Name     string          `json:"name"`
	Model    string          `json:"model"`
	Known    bool            `json:"known"` // noch in der Geräteliste
	Ready    bool            `json:"ready"` // kann jetzt gesichert werden
	Locked   bool            `json:"locked"`
	Last     *BackupInfo     `json:"last,omitempty"`
	Notes    []string        `json:"notes,omitempty"`
	Versions []backupVersion `json:"versions"`
}

// locked: Das Shelly ist passwortgeschützt, die Oberfläche aber nicht. Der
// Inhalt der Sicherung wäre dann für jeden im Netz lesbar, obwohl das Gerät
// selbst ihn schützt.
func (w *Web) locked(f *BackupFile) bool { return f.Auth && !w.cfg.Get().webAuthEnabled() }

const lockedMsg = "Dieses Shelly ist passwortgeschützt. Seine Sicherung ist erst abrufbar, wenn auch diese Oberfläche ein Passwort hat (Einstellungen → Weboberfläche)."

func (w *Web) backupList(rw http.ResponseWriter, _ *http.Request) {
	c := w.cfg.Get()
	list := []backupDevice{}
	seen := map[string]bool{}
	add := func(bd backupDevice) {
		seen[bd.MAC] = true
		bd.Versions = []backupVersion{}
		for _, id := range w.bk.versions(bd.MAC) {
			at, _ := time.Parse(backupIDFmt, id)
			v := backupVersion{ID: id, At: at}
			if fi, err := os.Stat(w.bk.path(bd.MAC, id)); err == nil {
				v.Size = fi.Size()
			}
			bd.Versions = append(bd.Versions, v)
		}
		if f := w.bk.newest(bd.MAC); f != nil {
			bd.Locked, bd.Notes = w.locked(f), f.Notes
			if !bd.Known {
				bd.Name, bd.Model = f.Name, modelName(f.Model, f.App)
			}
		}
		if bd.Known || len(bd.Versions) > 0 {
			list = append(list, bd)
		}
	}
	for _, d := range w.st.list() {
		add(backupDevice{MAC: d.MAC, Name: d.Name, Model: d.ModelName, Known: true, Ready: canRead(&d), Last: d.Backup})
	}
	if w.bk.dir != "" {
		entries, _ := os.ReadDir(w.bk.dir)
		for _, e := range entries {
			if reMAC.MatchString(e.Name()) && !seen[e.Name()] {
				add(backupDevice{MAC: e.Name()})
			}
		}
	}
	writeJSON(rw, map[string]any{"enabled": c.Backup, "persistent": w.bk.dir != "", "keep": c.BackupKeep, "now": time.Now(), "devices": list})
}

func (w *Web) backupNow(rw http.ResponseWriter, r *http.Request) {
	d, ok := w.st.get(r.PathValue("mac"))
	switch {
	case !ok:
		http.NotFound(rw, r)
		return
	case !canRead(&d):
		http.Error(rw, "Gerät ist nicht online oder das Shelly-Passwort fehlt", http.StatusConflict)
		return
	}
	if err := w.bk.backup(r.Context(), d); err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, errBackupBusy) {
			code = http.StatusConflict
		}
		http.Error(rw, "Sicherung fehlgeschlagen: "+err.Error(), code)
		return
	}
	nu, _ := w.st.get(d.MAC)
	writeJSON(rw, map[string]any{"changed": nu.Backup != nil && nu.Backup.Changed.Equal(nu.Backup.At)})
}

// loadReq lädt die Sicherung aus dem Pfad und prüft den Zugriff.
func (w *Web) loadReq(rw http.ResponseWriter, r *http.Request) (*BackupFile, bool) {
	mac, id := normMAC(r.PathValue("mac")), r.PathValue("id")
	if w.bk.dir == "" || !reMAC.MatchString(mac) || !reBackupID.MatchString(id) {
		http.NotFound(rw, r)
		return nil, false
	}
	f, err := w.bk.load(mac, id)
	if err != nil {
		http.NotFound(rw, r)
		return nil, false
	}
	if w.locked(f) {
		http.Error(rw, lockedMsg, http.StatusForbidden)
		return nil, false
	}
	return f, true
}

func (w *Web) backupGet(rw http.ResponseWriter, r *http.Request) {
	f, ok := w.loadReq(rw, r)
	if !ok {
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Content-Disposition", `attachment; filename="`+backupFilename(f)+`"`)
	enc := json.NewEncoder(rw)
	enc.SetIndent("", " ")
	_ = enc.Encode(f)
}

func backupFilename(f *BackupFile) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '_'
	}, f.Name)
	return "shelly-" + f.MAC + "-" + name + "-" + f.Created.Format(backupIDFmt) + ".json"
}

// backupDiff vergleicht eine Sicherung mit der vorherigen.
func (w *Web) backupDiff(rw http.ResponseWriter, r *http.Request) {
	f, ok := w.loadReq(rw, r)
	if !ok {
		return
	}
	ids := w.bk.versions(f.MAC)
	i := slices.Index(ids, r.PathValue("id"))
	if i < 0 || i+1 >= len(ids) {
		writeJSON(rw, map[string]any{"first": true, "changes": []diffEntry{}, "total": 0})
		return
	}
	old, err := w.bk.load(f.MAC, ids[i+1])
	if err != nil {
		http.Error(rw, "vorherige Sicherung nicht lesbar", http.StatusInternalServerError)
		return
	}
	if w.locked(old) {
		http.Error(rw, lockedMsg, http.StatusForbidden)
		return
	}
	ch := diffBackups(old, f)
	n := len(ch)
	writeJSON(rw, map[string]any{"previous": old.Created, "changes": ch[:min(n, maxDiff)], "total": n})
}

func (w *Web) backupDelete(rw http.ResponseWriter, r *http.Request) {
	mac := normMAC(r.PathValue("mac"))
	if w.bk.dir == "" || !reMAC.MatchString(mac) || len(w.bk.versions(mac)) == 0 {
		http.NotFound(rw, r)
		return
	}
	w.bk.fmu.Lock()
	err := os.RemoveAll(filepath.Join(w.bk.dir, mac))
	w.bk.fmu.Unlock()
	if err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

// backupZip liefert die jeweils neueste Sicherung aller Geräte.
func (w *Web) backupZip(rw http.ResponseWriter, r *http.Request) {
	var macs []string
	if w.bk.dir != "" {
		entries, _ := os.ReadDir(w.bk.dir)
		for _, e := range entries {
			if !reMAC.MatchString(e.Name()) {
				continue
			}
			f := w.bk.newest(e.Name())
			if f == nil {
				continue
			}
			if w.locked(f) {
				http.Error(rw, lockedMsg, http.StatusForbidden)
				return
			}
			macs = append(macs, e.Name())
		}
	}
	if len(macs) == 0 {
		http.Error(rw, "Noch keine Sicherungen vorhanden", http.StatusNotFound)
		return
	}
	rw.Header().Set("Content-Type", "application/zip")
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Content-Disposition", `attachment; filename="shelly-sicherungen-`+w.bk.now().Format("20060102")+`.zip"`)
	zw := zip.NewWriter(rw)
	for _, mac := range macs {
		f := w.bk.newest(mac)
		if f == nil || w.locked(f) {
			continue
		}
		raw, err := json.MarshalIndent(f, "", " ")
		if err != nil {
			continue
		}
		e, err := zw.CreateHeader(&zip.FileHeader{Name: backupFilename(f), Method: zip.Deflate, Modified: f.Created})
		if err != nil {
			return
		}
		if _, err := e.Write(raw); err != nil {
			return
		}
	}
	_ = zw.Close()
}
