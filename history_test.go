package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const tMAC = "A8032AB12345"

func testHistory(t *testing.T, dir string, now *time.Time) *History {
	t.Helper()
	rt := testConfig("")
	rt.Get().DataDir = dir
	h := newHistory(rt)
	h.now = func() time.Time { return *now }
	h.load()
	return h
}

func meter(kwh, watt float64) *Device {
	return &Device{RSSI: ptr(-60), Detail: &Detail{Components: []Component{{Kind: "switch", ID: 0, Values: []Value{
		{"Leistung", watt, "W"}, {"Energie gesamt", kwh, "kWh"}, {"Temperatur", 40.0, "°C"}}}}}}
}

func near(a, b float64) bool { return a-b < 1e-6 && b-a < 1e-6 }

func TestHistoryAggregates(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 3, 31, 22, 0, 0, 0, time.Local)
	h := testHistory(t, dir, &now)
	kwh := 100.0
	// 6 h lang 600 W, alle 5 min; dabei über Tages- und Monatsgrenze und mit
	// einem Neustart nach der Hälfte
	for i := 0; i <= 72; i++ {
		h.observe(tMAC, meter(kwh, 600))
		h.polled(tMAC, i%10 != 0)
		h.tick()
		if i == 36 {
			h.save()
			h = testHistory(t, dir, &now)
		}
		kwh += 0.05
		now = now.Add(5 * time.Minute)
	}
	now = now.Add(-5 * time.Minute)
	_, _, rows, ok := h.query(tMAC, "24h")
	if !ok || len(rows) != 7 {
		t.Fatalf("Stunden: %d", len(rows))
	}
	sum, polls := 0.0, 0
	for _, r := range rows {
		c := r.Chans["switch:0"]
		sum += *c.Energy
		polls += r.OK + r.Fail
		if !near(c.Power.Max, 600) || !near(c.Temp.Min, 40) || r.RSSI.Min != -60 {
			t.Fatalf("Werte: %+v", c)
		}
	}
	if !near(sum, 3.6) || polls != 73 {
		t.Fatalf("Summe %v, Abfragen %d", sum, polls)
	}
	_, _, days, _ := h.query(tMAC, "30d")
	if len(days) != 2 || !near(*days[0].Chans["switch:0"].Energy, 1.15) {
		t.Fatalf("Tage: %d %v", len(days), *days[0].Chans["switch:0"].Energy)
	}
	_, _, months, _ := h.query(tMAC, "12m")
	if len(months) != 2 || !near(*months[0].Chans["switch:0"].Energy+*months[1].Chans["switch:0"].Energy, 3.6) {
		t.Fatalf("Monate: %d", len(months))
	}
	// Lesen darf den Stand nicht verändern
	if _, _, again, _ := h.query(tMAC, "24h"); !near(*again[6].Chans["switch:0"].Energy, *rows[6].Chans["switch:0"].Energy) {
		t.Fatal("zweites Lesen liefert andere Werte")
	}
}

func TestCounterDelta(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		name            string
		last, now, want float64
		gap             time.Duration
	}{
		{"normal", 10, 10.5, 0.5, time.Hour},
		{"zurückgesetzt", 10, 0.2, 0.2, time.Hour},
		{"kleiner Rest verloren", 10, 9.9, 0, time.Minute},
		{"unplausibler Sprung", 10, 5000, 0, time.Minute},
		{"lange Pause", 10, 60, 50, 48 * time.Hour},
	} {
		d := &devHist{}
		if v := d.delta("x", c.last, t0); v != 0 {
			t.Fatalf("%s: erster Stand zählt %v", c.name, v)
		}
		if v := d.delta("x", c.now, t0.Add(c.gap)); !near(v, c.want) {
			t.Errorf("%s: %v statt %v", c.name, v, c.want)
		}
	}
}

func TestHistoryCrashAndPrune(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 10, 12, 30, 0, 0, time.Local)
	h := testHistory(t, dir, &now)
	h.observe(tMAC, meter(1, 100))
	now = now.Add(5 * time.Minute)
	h.observe(tMAC, meter(1.01, 100))
	h.save()
	old, _ := os.ReadFile(filepath.Join(dir, "history", "state.json"))
	now = now.Add(10 * time.Minute)
	h.observe(tMAC, meter(1.02, 100))
	now = now.Add(30 * time.Minute)
	h.tick()
	// Absturz: Zeile geschrieben, Zwischenstand aber noch der alte; dazu eine
	// angefangene Zeile
	if err := os.WriteFile(filepath.Join(dir, "history", "state.json"), old, 0o644); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(filepath.Join(dir, "history", hourFile(tMAC, now)), os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"t":17`)
	f.Close()
	h = testHistory(t, dir, &now)
	h.tick()
	_, _, rows, _ := h.query(tMAC, "24h")
	if len(rows) != 1 || !near(*rows[0].Chans["switch:0"].Energy, 0.02) {
		t.Fatalf("nach Absturz: %d Zeilen, %+v", len(rows), rows[0].Chans["switch:0"])
	}

	h.cfg.Get().HistoryDays = 31
	now = now.AddDate(0, 0, 40)
	h.prune()
	if _, err := os.Stat(filepath.Join(dir, "history", tMAC, "h-2026-06.jsonl")); err != nil {
		t.Fatal("Monat wurde zu früh gelöscht")
	}
	now = now.AddDate(0, 0, 30)
	h.prune()
	if _, err := os.Stat(filepath.Join(dir, "history", tMAC, "h-2026-06.jsonl")); !os.IsNotExist(err) {
		t.Fatal("alte Stundenwerte nicht gelöscht")
	}
}

func TestHistoryAPI(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 10, 0, 0, time.Local)
	h := testHistory(t, t.TempDir(), &now)
	st := newStore(h.cfg)
	st.hist = h
	dev := func(k float64) *Device {
		d := meter(k, 60)
		d.MAC, d.IP, d.Name, d.FWVersion = tMAC, "10.0.0.5", "Büro", "1.4.4"
		return d
	}
	now = now.Add(-20 * time.Minute) // 28.02., 23:50
	st.apply(dev(5), "scan")
	now = now.Add(5 * time.Minute)
	st.apply(dev(5.1), "poll")
	now = now.Add(15 * time.Minute)
	st.apply(dev(5.3), "poll")
	srv := httptest.NewServer((&Web{cfg: h.cfg, st: st, hist: h, pr: newProber(h.cfg, st)}).handler())
	defer srv.Close()
	get := func(path string) (int, string) {
		r, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			sb.Write(buf[:n])
			if err != nil {
				return r.StatusCode, sb.String()
			}
		}
	}
	c, body := get("/api/energy")
	var e struct{ Rows []energyRow }
	if json.Unmarshal([]byte(body), &e) != nil || c != 200 || len(e.Rows) != 1 {
		t.Fatalf("energy %d: %s", c, body)
	}
	if r := e.Rows[0]; !near(r.Today.E, 0.2) || !near(r.Yesterday.E, 0.1) || !near(r.Month.E, 0.2) || !near(r.LastMonth.E, 0.1) || !near(r.Year.E, 0.3) {
		t.Fatalf("Zeiträume: %+v", r)
	}
	if c, body = get("/api/devices/" + tMAC + "/history?range=24h&format=csv"); c != 200 || !strings.Contains(body, ";0,2;") {
		t.Fatalf("CSV %d: %s", c, body)
	}
	if c, body = get("/api/devices/" + tMAC + "/history?range=30d"); c != 200 || strings.Count(body, `"t":`) < 2 {
		t.Fatalf("JSON %d: %s", c, body)
	}
	if c, _ = get("/api/devices/" + tMAC + "/history?range=x"); c != 400 {
		t.Fatalf("ungültiger Bereich: %d", c)
	}
}

// Über die Zeitumstellungen hinweg müssen Tages- und Monatsanfänge der
// Zeilen genau auf die Zeitachse fallen.
func TestSlotsMatchBuckets(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip(err)
	}
	for _, now := range []time.Time{time.Date(2026, 3, 30, 12, 0, 0, 0, loc), time.Date(2026, 10, 26, 0, 5, 0, 0, loc)} {
		want := map[string]int64{"24h": hourStart(now), "7d": hourStart(now), "30d": dayStart(now), "12m": monthStart(now)}
		for rng, r := range histRanges {
			s := slots(r.step, r.from(now), now)
			if s[len(s)-1] != want[rng] {
				t.Errorf("%s bei %s: letzter Slot %d statt %d", rng, now, s[len(s)-1], want[rng])
			}
		}
		if n := len(slots("day", histRanges["30d"].from(now), now)); n != 30 {
			t.Errorf("30d: %d Slots", n)
		}
	}
}
