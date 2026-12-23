package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Verlauf: verdichtet die ohnehin abgefragten Messwerte zu Stunden- und
// Tageswerten. Im RAM liegen nur die laufende Stunde und der laufende Tag,
// alles andere steht als JSON-Zeilen unter DATA_DIR/history/<MAC>/:
//   h-2026-12.jsonl  Stundenwerte, eine Datei je Monat (Aufbewahrung einstellbar)
//   d-2026.jsonl     Tageswerte, eine Datei je Jahr (bleiben erhalten)
//   ../state.json    laufende Stunde/Tag und letzte Zählerstände

const (
	histSaveEvery = 5 * time.Minute  // Zwischenstand sichern
	histMinGap    = 20 * time.Second // dichtere Messungen (offene Detailseite) nicht mitteln
	maxPlausKW    = 100.0            // größere Zählersprünge sind keine echten Verbräuche
)

// agg ist Mittel/Min/Max eines Messwerts.
type agg struct {
	Sum float64 `json:"s"`
	N   int     `json:"n"`
	Min float64 `json:"lo"`
	Max float64 `json:"hi"`
}

func (a *agg) add(v float64) *agg {
	if a == nil {
		return &agg{v, 1, v, v}
	}
	a.Sum += v
	a.N++
	a.Min, a.Max = min(a.Min, v), max(a.Max, v)
	return a
}

func (a *agg) merge(b *agg) *agg {
	switch {
	case b == nil:
		return a
	case a == nil:
		c := *b
		return &c
	}
	a.Sum += b.Sum
	a.N += b.N
	a.Min, a.Max = min(a.Min, b.Min), max(a.Max, b.Max)
	return a
}

func (a *agg) clone() *agg { return (*agg)(nil).merge(a) }

// chanBucket sind die Werte eines Kanals (z.B. "switch:0") in einem Zeitraum.
type chanBucket struct {
	Energy *float64 `json:"e,omitempty"` // Verbrauch in kWh
	Return *float64 `json:"r,omitempty"` // Einspeisung in kWh
	Power  *agg     `json:"p,omitempty"` // W
	Temp   *agg     `json:"t,omitempty"` // °C
	Hum    *agg     `json:"h,omitempty"` // %
}

type bucket struct {
	T     int64                  `json:"t"` // Beginn, Unixzeit
	OK    int                    `json:"ok,omitempty"`
	Fail  int                    `json:"f,omitempty"`
	RSSI  *agg                   `json:"w,omitempty"`
	Bat   *agg                   `json:"b,omitempty"`
	Chans map[string]*chanBucket `json:"c,omitempty"`
}

func (b *bucket) ch(key string) *chanBucket {
	if b.Chans == nil {
		b.Chans = map[string]*chanBucket{}
	}
	c := b.Chans[key]
	if c == nil {
		c = &chanBucket{}
		b.Chans[key] = c
	}
	return c
}

func addF(p *float64, v *float64) *float64 {
	if v == nil {
		return p
	}
	s := *v
	if p != nil {
		s += *p
	}
	s = round(s, 6)
	return &s
}

func (b *bucket) merge(o *bucket) {
	b.OK += o.OK
	b.Fail += o.Fail
	b.RSSI, b.Bat = b.RSSI.merge(o.RSSI), b.Bat.merge(o.Bat)
	for k, oc := range o.Chans {
		c := b.ch(k)
		c.Energy, c.Return = addF(c.Energy, oc.Energy), addF(c.Return, oc.Return)
		c.Power, c.Temp, c.Hum = c.Power.merge(oc.Power), c.Temp.merge(oc.Temp), c.Hum.merge(oc.Hum)
	}
}

// samples ist ein Maß dafür, wie viele Messungen in b stecken.
func (b *bucket) samples() int {
	n := b.OK + b.Fail
	add := func(a *agg) {
		if a != nil {
			n += a.N
		}
	}
	add(b.RSSI)
	add(b.Bat)
	for _, c := range b.Chans {
		add(c.Power)
		add(c.Temp)
		add(c.Hum)
	}
	return n
}

func (b *bucket) clone() *bucket {
	c := &bucket{T: b.T}
	c.merge(b)
	return c
}

// counter ist der zuletzt gesehene Zählerstand.
type counter struct {
	V float64 `json:"v"`
	T int64   `json:"t"`
}

type devHist struct {
	Hour  *bucket            `json:"hour,omitempty"`
	Day   *bucket            `json:"day,omitempty"`
	Cnt   map[string]counter `json:"cnt,omitempty"`
	gauge time.Time          // letzte gemittelte Messung
}

type histRow struct {
	file string // relativ zu dir
	b    *bucket
}

type History struct {
	cfg *Runtime
	dir string // leer = keine Persistenz, Verlauf aus

	mu      sync.Mutex
	devs    map[string]*devHist
	pending []histRow // abgeschlossen, noch nicht geschrieben
	dirty   bool
	fmu     sync.Mutex // Dateizugriffe; immer vor mu nehmen
	now     func() time.Time
}

func newHistory(cfg *Runtime) *History {
	h := &History{cfg: cfg, devs: map[string]*devHist{}, now: time.Now}
	if d := cfg.Get().DataDir; d != "" {
		h.dir = filepath.Join(d, "history")
	}
	return h
}

func (h *History) enabled() bool { return h != nil && h.dir != "" && h.cfg.Get().History }

func hourStart(t time.Time) int64 { return t.Unix() / 3600 * 3600 }
func dayStart(t time.Time) int64 {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location()).Unix()
}
func monthStart(t time.Time) int64 {
	y, m, _ := t.Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, t.Location()).Unix()
}

// buckets liefert die laufenden Zeiträume des Geräts (Aufrufer hält h.mu).
func (h *History) buckets(mac string, now time.Time) (*devHist, *bucket, *bucket) {
	d := h.devs[mac]
	if d == nil {
		d = &devHist{Cnt: map[string]counter{}}
		h.devs[mac] = d
	}
	h.roll(mac, d, now)
	if d.Hour == nil {
		d.Hour = &bucket{T: hourStart(now)}
	}
	if d.Day == nil {
		d.Day = &bucket{T: dayStart(now)}
	}
	h.dirty = true
	return d, d.Hour, d.Day
}

// roll schließt abgelaufene Zeiträume ab (Aufrufer hält h.mu).
func (h *History) roll(mac string, d *devHist, now time.Time) {
	loc := now.Location()
	if d.Hour != nil && d.Hour.T != hourStart(now) {
		h.pending = append(h.pending, histRow{hourFile(mac, time.Unix(d.Hour.T, 0).In(loc)), d.Hour})
		d.Hour, h.dirty = nil, true
	}
	if d.Day != nil && d.Day.T != dayStart(now) {
		h.pending = append(h.pending, histRow{dayFile(mac, time.Unix(d.Day.T, 0).In(loc)), d.Day})
		d.Day, h.dirty = nil, true
	}
}

func hourFile(mac string, t time.Time) string {
	return filepath.Join(mac, "h-"+t.Format("2006-01")+".jsonl")
}
func dayFile(mac string, t time.Time) string {
	return filepath.Join(mac, "d-"+t.Format("2006")+".jsonl")
}

// observe übernimmt die Messwerte einer Abfrage.
func (h *History) observe(mac string, obs *Device) {
	if !h.enabled() || (obs.Detail == nil && obs.RSSI == nil && obs.Battery == nil) {
		return
	}
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	d, hour, day := h.buckets(mac, now)
	gauges := now.Sub(d.gauge) >= histMinGap
	if gauges && obs.Detail != nil {
		d.gauge = now
	}
	for _, b := range []*bucket{hour, day} {
		if gauges && obs.RSSI != nil {
			b.RSSI = b.RSSI.add(float64(*obs.RSSI))
		}
		if gauges && obs.Battery != nil {
			b.Bat = b.Bat.add(float64(*obs.Battery))
		}
	}
	if obs.Detail == nil {
		return
	}
	for _, c := range obs.Detail.Components {
		key := c.Kind + ":" + strconv.Itoa(c.ID)
		for _, v := range c.Values {
			f, ok := v.V.(float64)
			if !ok {
				continue
			}
			switch v.Label {
			case "Energie gesamt", "Einspeisung gesamt":
				ret := v.Label == "Einspeisung gesamt"
				ck := key
				if ret {
					ck += "/r"
				}
				delta := d.delta(ck, f, now)
				for _, b := range []*bucket{hour, day} {
					if cb := b.ch(key); ret {
						cb.Return = addF(cb.Return, &delta)
					} else {
						cb.Energy = addF(cb.Energy, &delta)
					}
				}
			case "Leistung", "Wirkleistung", "Gesamtleistung":
				for _, b := range []*bucket{hour, day} {
					if gauges {
						cb := b.ch(key)
						cb.Power = cb.Power.add(f)
					}
				}
			case "Temperatur":
				for _, b := range []*bucket{hour, day} {
					if gauges {
						cb := b.ch(key)
						cb.Temp = cb.Temp.add(f)
					}
				}
			case "Luftfeuchte":
				for _, b := range []*bucket{hour, day} {
					if gauges {
						cb := b.ch(key)
						cb.Hum = cb.Hum.add(f)
					}
				}
			}
		}
	}
}

// delta liefert den Zuwachs seit dem letzten Zählerstand. Läuft der Zähler
// rückwärts, wurde er zurückgesetzt (Gen1-Relais bei jedem Neustart) und der
// neue Stand ist der Verbrauch seither. Ein nur geringfügig kleinerer Stand
// ist kein Zurücksetzen, sondern ein nach Stromausfall verlorener Rest.
func (d *devHist) delta(key string, v float64, now time.Time) float64 {
	if d.Cnt == nil {
		d.Cnt = map[string]counter{}
	}
	last, ok := d.Cnt[key]
	d.Cnt[key] = counter{v, now.Unix()}
	if !ok {
		return 0
	}
	diff := v - last.V
	if diff < 0 {
		if v > last.V/2 {
			return 0
		}
		diff = v
	}
	hours := float64(now.Unix()-last.T)/3600 + 1.0/60
	if diff > maxPlausKW*hours {
		return 0
	}
	return diff
}

// polled zählt, ob das Gerät bei der regelmäßigen Abfrage geantwortet hat.
func (h *History) polled(mac string, ok bool) {
	if !h.enabled() || mac == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, hour, day := h.buckets(mac, h.now())
	for _, b := range []*bucket{hour, day} {
		if ok {
			b.OK++
		} else {
			b.Fail++
		}
	}
}

// ---- Dateien ----

func (h *History) run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	h.prune()
	saved, pruned := h.now(), h.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h.tick()
		if now := h.now(); now.Sub(saved) >= histSaveEvery {
			h.save()
			saved = now
		}
		if now := h.now(); now.Sub(pruned) >= 24*time.Hour {
			h.prune()
			pruned = now
		}
	}
}

// tick schließt abgelaufene Zeiträume auch für Geräte ab, die sich nicht
// mehr melden, und schreibt fertige Zeilen weg.
func (h *History) tick() {
	if h.dir == "" {
		return
	}
	h.mu.Lock()
	for mac, d := range h.devs {
		h.roll(mac, d, h.now())
	}
	n := len(h.pending)
	h.mu.Unlock()
	if n > 0 {
		h.save()
	}
}

// save schreibt fertige Zeilen und danach den Zwischenstand.
func (h *History) save() {
	if h == nil || h.dir == "" {
		return
	}
	h.fmu.Lock()
	defer h.fmu.Unlock()
	h.mu.Lock()
	rows := h.pending
	h.pending = nil
	dirty := h.dirty
	h.dirty = false
	state, err := json.Marshal(h.devs)
	h.mu.Unlock()
	if !dirty && len(rows) == 0 {
		return
	}
	var failed []histRow
	for _, r := range rows {
		if e := appendRow(filepath.Join(h.dir, r.file), r.b); e != nil {
			err = e
			failed = append(failed, r)
		}
	}
	if err == nil {
		if err = os.MkdirAll(h.dir, 0o755); err == nil {
			err = writeAtomic(filepath.Join(h.dir, "state.json"), state, 0o644)
		}
	}
	if err != nil {
		log.Printf("Verlauf speichern: %v", err)
		h.mu.Lock()
		// Platte voll o.ä.: begrenzt aufheben und später erneut versuchen
		h.pending = append(failed, h.pending...)
		if n := len(h.pending); n > 2000 {
			h.pending = h.pending[n-2000:]
		}
		h.dirty = true
		h.mu.Unlock()
	}
}

func appendRow(path string, b *bucket) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	// Zeilenumbruch voran: nach einem Absturz mitten im Schreiben bleibt so
	// nur die angefangene Zeile unlesbar.
	_, err = f.Write(append(append([]byte{'\n'}, raw...), '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (h *History) load() {
	if h.dir == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(h.dir, "state.json"))
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Verlauf nicht lesbar: %v", err)
		}
		return
	}
	devs := map[string]*devHist{}
	if err := json.Unmarshal(raw, &devs); err != nil {
		log.Printf("Verlauf: state.json defekt, laufende Stunde beginnt neu: %v", err)
		return
	}
	for k, d := range devs {
		if d == nil {
			delete(devs, k)
		}
	}
	h.mu.Lock()
	h.devs = devs
	h.mu.Unlock()
}

// prune löscht Stundendateien, die älter als die Aufbewahrung sind.
func (h *History) prune() {
	if h.dir == "" {
		return
	}
	days := h.cfg.Get().HistoryDays
	if days <= 0 {
		return
	}
	now := h.now()
	limit := now.AddDate(0, 0, -days)
	files, _ := filepath.Glob(filepath.Join(h.dir, "*", "h-*.jsonl"))
	h.fmu.Lock()
	defer h.fmu.Unlock()
	for _, f := range files {
		m := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "h-"), ".jsonl")
		t, err := time.ParseInLocation("2006-01", m, now.Location())
		if err == nil && t.AddDate(0, 1, 0).Before(limit) {
			_ = os.Remove(f)
		}
	}
}

// read liefert Stunden- (hourly) oder Tageswerte ab from, aufsteigend und
// einschließlich des laufenden Zeitraums.
func (h *History) read(mac string, from time.Time, hourly bool) []*bucket {
	if h == nil || h.dir == "" {
		return nil
	}
	now := h.now()
	from = from.In(now.Location())
	var files []string
	if hourly {
		for t := time.Unix(monthStart(from), 0).In(now.Location()); !t.After(now); t = t.AddDate(0, 1, 0) {
			files = append(files, hourFile(mac, t))
		}
	} else {
		for y := from.Year(); y <= now.Year(); y++ {
			files = append(files, filepath.Join(mac, "d-"+strconv.Itoa(y)+".jsonl"))
		}
	}
	// Doppelt vorkommen kann ein Zeitraum nur, wenn der Watcher zwischen dem
	// Anhängen der Zeile und dem Sichern des Zwischenstands abgestürzt ist.
	// Beide Zeilen beschreiben dann dasselbe: die vollständigere gilt.
	byT := map[int64]*bucket{}
	add := func(b *bucket) {
		if b == nil || b.T < from.Unix() {
			return
		}
		if o := byT[b.T]; o == nil || b.samples() >= o.samples() {
			byT[b.T] = b
		}
	}
	h.fmu.Lock()
	defer h.fmu.Unlock()
	for _, f := range files {
		readRows(filepath.Join(h.dir, f), add)
	}
	h.mu.Lock()
	for _, r := range h.pending {
		if slices.Contains(files, r.file) {
			add(r.b.clone())
		}
	}
	if d := h.devs[mac]; d != nil {
		cur := d.Day
		if hourly {
			cur = d.Hour
		}
		if cur != nil {
			add(cur.clone())
		}
	}
	h.mu.Unlock()
	out := make([]*bucket, 0, len(byT))
	for _, b := range byT {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].T < out[j].T })
	return out
}

func readRows(path string, add func(*bucket)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var b bucket
		if json.Unmarshal(line, &b) == nil && b.T > 0 {
			add(&b)
		}
	}
}

func byMonth(days []*bucket, loc *time.Location) []*bucket {
	var out []*bucket
	for _, d := range days {
		t := monthStart(time.Unix(d.T, 0).In(loc))
		if n := len(out); n == 0 || out[n-1].T != t {
			out = append(out, &bucket{T: t})
		}
		out[len(out)-1].merge(d)
	}
	return out
}

// ---- Web ----

type histRange struct {
	step string // hour | day | month
	from func(now time.Time) int64
}

var histRanges = map[string]histRange{
	"24h": {"hour", func(n time.Time) int64 { return hourStart(n.Add(-23 * time.Hour)) }},
	"7d":  {"hour", func(n time.Time) int64 { return dayStart(n.AddDate(0, 0, -6)) }},
	"30d": {"day", func(n time.Time) int64 { return dayStart(n.AddDate(0, 0, -29)) }},
	"12m": {"month", func(n time.Time) int64 {
		return time.Date(n.Year(), n.Month()-11, 1, 0, 0, 0, 0, n.Location()).Unix()
	}},
}

func (h *History) query(mac, rng string) (histRange, int64, []*bucket, bool) {
	r, ok := histRanges[rng]
	if !ok {
		return r, 0, nil, false
	}
	now := h.now()
	from := r.from(now)
	rows := h.read(mac, time.Unix(from, 0), r.step == "hour")
	if r.step == "month" {
		rows = byMonth(rows, now.Location())
	}
	if rows == nil {
		rows = []*bucket{}
	}
	return r, from, rows, true
}

// slots liefert die Anfänge aller Zeiträume von from bis now. Die Oberfläche
// zeichnet danach, Lücken bleiben so sichtbar.
func slots(step string, from int64, now time.Time) []int64 {
	var out []int64
	for t := time.Unix(from, 0).In(now.Location()); !t.After(now); {
		out = append(out, t.Unix())
		switch step {
		case "hour":
			t = t.Add(time.Hour)
		case "day":
			t = t.AddDate(0, 0, 1)
		default:
			t = t.AddDate(0, 1, 0)
		}
	}
	return out
}

// histChannels: Anzeigenamen der Kanäle, die im Verlauf vorkommen.
func histChannels(d *Device) map[string]string {
	names := map[string]string{}
	if d.Detail != nil {
		for _, c := range d.Detail.Components {
			if c.Name != "" {
				names[c.Kind+":"+strconv.Itoa(c.ID)] = c.Name
			}
		}
	}
	return names
}

func (w *Web) history(rw http.ResponseWriter, r *http.Request) {
	d, ok := w.st.get(r.PathValue("mac"))
	if !ok {
		http.NotFound(rw, r)
		return
	}
	rng := r.FormValue("range")
	hr, from, rows, ok := w.hist.query(d.MAC, rng)
	if !ok {
		http.Error(rw, "range: 24h, 7d, 30d oder 12m", http.StatusBadRequest)
		return
	}
	if r.FormValue("format") == "csv" {
		w.historyCSV(rw, d, rng, hr.step, rows)
		return
	}
	writeJSON(rw, map[string]any{"enabled": w.hist.enabled(), "step": hr.step, "slots": slots(hr.step, from, w.hist.now()),
		"names": histChannels(&d), "sleepy": d.Sleepy, "rows": rows})
}

func (w *Web) historyCSV(rw http.ResponseWriter, d Device, rng, step string, rows []*bucket) {
	rw.Header().Set("Content-Type", "text/csv; charset=utf-8")
	rw.Header().Set("Content-Disposition", `attachment; filename="verlauf-`+d.MAC+`-`+rng+`.csv"`)
	rw.Write([]byte("\xef\xbb\xbf"))
	cw := csv.NewWriter(rw)
	cw.Comma = ';'
	_ = cw.Write([]string{"Beginn", "Kanal", "Name", "Verbrauch kWh", "Einspeisung kWh", "Leistung Mittel W", "Leistung Max W",
		"Temperatur Mittel °C", "Temperatur Min °C", "Temperatur Max °C", "Luftfeuchte Mittel %", "WLAN Mittel dBm", "Batterie %", "Erreichbar %"})
	num := func(v float64, n int) string {
		return strings.Replace(strconv.FormatFloat(round(v, n), 'f', -1, 64), ".", ",", 1)
	}
	fp := func(p *float64) string {
		if p == nil {
			return ""
		}
		return num(*p, 3)
	}
	avg := func(a *agg) string {
		if a == nil || a.N == 0 {
			return ""
		}
		return num(a.Sum/float64(a.N), 1)
	}
	lo, hi := func(a *agg) string {
		if a == nil {
			return ""
		}
		return num(a.Min, 1)
	}, func(a *agg) string {
		if a == nil {
			return ""
		}
		return num(a.Max, 1)
	}
	names := histChannels(&d)
	layout := map[string]string{"hour": "02.01.2006 15:04", "day": "02.01.2006", "month": "01.2006"}[step]
	loc := w.hist.now().Location()
	for _, b := range rows {
		at := time.Unix(b.T, 0).In(loc).Format(layout)
		up := ""
		if n := b.OK + b.Fail; n > 0 {
			up = num(100*float64(b.OK)/float64(n), 1)
		}
		_ = cw.Write([]string{at, "Gerät", d.Name, "", "", "", "", "", "", "", "", avg(b.RSSI), avg(b.Bat), up})
		for _, k := range sortedKeys(b.Chans) {
			c := b.Chans[k]
			_ = cw.Write([]string{at, k, names[k], fp(c.Energy), fp(c.Return), avg(c.Power), hi(c.Power), avg(c.Temp), lo(c.Temp), hi(c.Temp), avg(c.Hum), "", "", ""})
		}
	}
	cw.Flush()
}

func sortedKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// energySum ist Verbrauch und Einspeisung in kWh.
type energySum struct {
	E float64  `json:"e"`
	R *float64 `json:"r,omitempty"`
}

type energyRow struct {
	MAC       string    `json:"mac"`
	Device    string    `json:"device"`
	Model     string    `json:"model"`
	Channel   string    `json:"channel"`
	Name      string    `json:"name,omitempty"`
	Today     energySum `json:"today"`
	Yesterday energySum `json:"yesterday"`
	Month     energySum `json:"month"`
	LastMonth energySum `json:"last_month"`
	Year      energySum `json:"year"`
	Since     int64     `json:"since"` // erster erfasster Tag in diesem Zeitraum
}

// energy: Verbrauch je Kanal über alle Geräte. Bewusst ohne Gesamtsumme: ein
// Hauptzähler enthält die nachgeordneten Geräte bereits.
func (w *Web) energy(rw http.ResponseWriter, _ *http.Request) {
	now := w.hist.now()
	loc := now.Location()
	today := dayStart(now)
	yesterday := dayStart(now.AddDate(0, 0, -1))
	month := monthStart(now)
	lastMonth := time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, loc).Unix()
	year := time.Date(now.Year(), 1, 1, 0, 0, 0, 0, loc).Unix()
	rows := []*energyRow{}
	for _, l := range w.st.list() {
		d, ok := w.st.get(l.MAC)
		if !ok {
			continue
		}
		names := histChannels(&d)
		byCh := map[string]*energyRow{}
		for _, b := range w.hist.read(d.MAC, time.Unix(min(year, lastMonth), 0), false) {
			for k, c := range b.Chans {
				if c.Energy == nil && c.Return == nil {
					continue
				}
				r := byCh[k]
				if r == nil {
					r = &energyRow{MAC: d.MAC, Device: d.Name, Model: d.ModelName, Channel: k, Name: names[k], Since: b.T}
					byCh[k] = r
				}
				add := func(s *energySum) {
					if c.Energy != nil {
						s.E = round(s.E+*c.Energy, 6)
					}
					s.R = addF(s.R, c.Return)
				}
				if b.T == today {
					add(&r.Today)
				}
				if b.T == yesterday {
					add(&r.Yesterday)
				}
				if b.T >= month {
					add(&r.Month)
				}
				if b.T >= lastMonth && b.T < month {
					add(&r.LastMonth)
				}
				if b.T >= year {
					add(&r.Year)
				}
			}
		}
		for _, k := range sortedKeys(byCh) {
			rows = append(rows, byCh[k])
		}
	}
	writeJSON(rw, map[string]any{"enabled": w.hist.enabled(), "persistent": w.hist.dir != "", "rows": rows})
}
