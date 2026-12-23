package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeConf simuliert ein Shelly mit auslesbarer Konfiguration. Die Listen
// kommen seitenweise, Skripte in Blöcken, die UTF-8-Zeichen zerschneiden.
type fakeConf struct {
	mu      sync.Mutex
	gen     int
	auth    bool
	rev     int
	timer   int
	kvs     string
	kvsList bool // items als Liste statt Objekt
	hookErr int
	mac     string
	code    string
	srv     *httptest.Server
}

func newFakeConf(t *testing.T, gen int) *fakeConf {
	f := &fakeConf{gen: gen, timer: 10, kvs: "a", mac: tMAC, code: strings.Repeat("let s = \"Tür € auf\"; // Prüfung\n", 120)}
	mux := http.NewServeMux()
	h := func(path string, fn func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.rev++ // flüchtige Werte ändern sich bei jeder Abfrage
			fn(w, r)
		})
	}
	h("/shelly", func(w http.ResponseWriter, r *http.Request) {
		if f.gen == 1 {
			fmt.Fprintf(w, `{"type":"SHSW-1","mac":"%s","auth":%v,"fw":"20230913-112003/v1.14.0-gcb84623"}`, f.mac, f.auth)
		} else {
			fmt.Fprintf(w, `{"id":"x-%s","mac":"%s","model":"SNSW-001X16EU","gen":2,"ver":"1.4.4","app":"Plus1","auth_en":%v}`, f.mac, f.mac, f.auth)
		}
	})
	// Gen1; kein /settings/actions (404)
	h("/settings", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"name":"Flur","time":"%d","unixtime":%d,"relays":[{"name":"Licht","ison":%v,"auto_off":%d}]}`, f.rev, f.rev, f.rev%2 == 0, f.timer)
	})
	mux.HandleFunc("/settings/actions", http.NotFound)
	// Gen2+
	h("/rpc/Shelly.GetConfig", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"sys":{"cfg_rev":%d},"switch:0":{"id":0,"auto_off_delay":%d}}`, f.rev, f.timer)
	})
	h("/rpc/Shelly.GetComponents", func(w http.ResponseWriter, r *http.Request) {
		o, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if o > 2 || r.URL.Query().Get("dynamic_only") != "true" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"components":[{"key":"boolean:%d","config":{"id":%d}}],"cfg_rev":%d,"offset":%d,"total":3}`, 200+o, 200+o, f.rev, o)
	})
	h("/rpc/Schedule.List", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"jobs":[{"id":1,"timespec":"0 0 22 * * *"}],"rev":%d}`, f.rev)
	})
	h("/rpc/Webhook.List", func(w http.ResponseWriter, r *http.Request) {
		if f.hookErr != 0 {
			http.Error(w, "x", f.hookErr)
			return
		}
		fmt.Fprintf(w, `{"hooks":[{"id":1,"urls":["http://x/"]}],"rev":%d}`, f.rev)
	})
	h("/rpc/KVS.GetMany", func(w http.ResponseWriter, r *http.Request) {
		o, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if f.kvsList {
			fmt.Fprintf(w, `{"items":[{"key":"k%d","etag":"%d","value":"%s"}],"offset":%d,"total":2}`, o, f.rev, f.kvs, o)
		} else {
			fmt.Fprintf(w, `{"items":{"k%d":{"etag":"%d","value":"%s"}},"offset":%d,"total":2}`, o, f.rev, f.kvs, o)
		}
	})
	h("/rpc/Script.List", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"scripts":[{"id":1,"name":"Tür","enable":true,"running":%v}]}`, f.rev%2 == 0)
	})
	h("/rpc/Script.GetCode", func(w http.ResponseWriter, r *http.Request) {
		o, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		n, _ := strconv.Atoi(r.URL.Query().Get("len"))
		end := min(o+n, len(f.code))
		// rohe Bytes wie auf dem Gerät, ohne Rücksicht auf UTF-8
		esc := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n").Replace(f.code[o:end])
		fmt.Fprintf(w, `{"data":"%s","left":%d}`, esc, len(f.code)-end)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeConf) set(fn func()) { f.mu.Lock(); fn(); f.mu.Unlock() }

func testBackups(t *testing.T, f *fakeConf, pass string) (*Backups, *Web) {
	rt := testConfig(pass)
	rt.Get().DataDir = t.TempDir()
	st := newStore(rt)
	pr := newProber(rt, st)
	b := newBackups(rt, st, pr)
	now := time.Now()
	b.now = func() time.Time { now = now.Add(time.Second); return now }
	auth := "none"
	if f.auth {
		auth = "ok"
	}
	st.apply(&Device{MAC: tMAC, IP: host(f.srv), Gen: f.gen, Name: "Flur", Model: "SHSW-1", AuthStatus: auth}, "scan")
	return b, &Web{cfg: rt, st: st, pr: pr, bk: b, hist: newHistory(rt)}
}

func (b *Backups) testRun(t *testing.T) error {
	t.Helper()
	d, _ := b.st.get(tMAC)
	return b.backup(context.Background(), d)
}

func TestBackupVersions(t *testing.T) {
	for _, gen := range []int{1, 2} {
		t.Run(fmt.Sprintf("Gen%d", gen), func(t *testing.T) {
			f := newFakeConf(t, gen)
			b, _ := testBackups(t, f, "")
			for range 3 { // nur flüchtige Werte ändern sich
				if err := b.testRun(t); err != nil {
					t.Fatal(err)
				}
			}
			if n := len(b.versions(tMAC)); n != 1 {
				t.Fatalf("%d Versionen ohne Änderung", n)
			}
			f.set(func() { f.timer = 99 })
			if err := b.testRun(t); err != nil {
				t.Fatal(err)
			}
			ids := b.versions(tMAC)
			if len(ids) != 2 {
				t.Fatalf("%d Versionen nach Änderung", len(ids))
			}
			nu, _ := b.load(tMAC, ids[0])
			old, _ := b.load(tMAC, ids[1])
			if d := diffBackups(old, nu); len(d) != 1 || d[0].Old != "10" || d[0].New != "99" || !strings.Contains(d[0].Path, "auto_off") {
				t.Fatalf("Vergleich: %+v", d)
			}
			// Aufbewahrung
			b.cfg.Get().BackupKeep = 2
			f.set(func() { f.timer = 5 })
			if err := b.testRun(t); err != nil || len(b.versions(tMAC)) != 2 || b.versions(tMAC)[1] != ids[0] {
				t.Fatalf("Aufbewahrung: %v %v", err, b.versions(tMAC))
			}
			// anderes Gerät unter der IP: nichts sichern
			f.set(func() { f.mac = "112233445566"; f.timer = 1 })
			if err := b.testRun(t); err == nil {
				t.Fatal("fremdes Gerät gesichert")
			}
			if d, _ := b.st.get(tMAC); d.Backup.Err == "" || d.Backup.OK.IsZero() || b.due(&d) {
				t.Fatalf("Status nach Fehler: %+v", d.Backup)
			}
		})
	}
}

func TestBackupGen2Parts(t *testing.T) {
	f := newFakeConf(t, 2)
	b, _ := testBackups(t, f, "")
	if err := b.testRun(t); err != nil {
		t.Fatal(err)
	}
	n := b.newest(tMAC)
	var scripts []scriptBackup
	if err := json.Unmarshal(n.Parts["scripts"], &scripts); err != nil || len(scripts) != 1 || scripts[0].Code != f.code || scripts[0].Name != "Tür" {
		t.Fatalf("Skript nicht vollständig: %v", err)
	}
	var comps []map[string]any
	var kvs map[string]string
	if json.Unmarshal(n.Parts["components"], &comps) != nil || len(comps) != 3 || json.Unmarshal(n.Parts["kvs"], &kvs) != nil || len(kvs) != 2 {
		t.Fatalf("Paging: %s %s", n.Parts["components"], n.Parts["kvs"])
	}
	// Nur KVS geändert (hier auch im Listenformat): neueste Version ersetzt
	f.set(func() { f.kvs, f.kvsList = "neu", true })
	if err := b.testRun(t); err != nil {
		t.Fatal(err)
	}
	if n2 := b.newest(tMAC); len(b.versions(tMAC)) != 1 || !strings.Contains(string(n2.Parts["kvs"]), "neu") || !n2.Created.Equal(n.Created) {
		t.Fatalf("KVS: %v %s", b.versions(tMAC), n2.Parts["kvs"])
	}
	// Störung bei einem Teil, der schon gesichert war: Fehler statt Scheinänderung
	f.set(func() { f.hookErr = 500 })
	if err := b.testRun(t); err == nil || len(b.versions(tMAC)) != 1 {
		t.Fatalf("Störung nicht erkannt: %v", err)
	}
	// Beim ersten Mal dagegen: Hinweis, Rest wird gesichert
	b2, _ := testBackups(t, f, "")
	if err := b2.testRun(t); err != nil || len(b2.newest(tMAC).Notes) != 1 {
		t.Fatalf("Hinweis fehlt: %v", err)
	}
}

func TestBackupAPI(t *testing.T) {
	f := newFakeConf(t, 2)
	f.auth = true // Shelly geschützt, Oberfläche zunächst nicht
	b, w := testBackups(t, f, "geheim")
	srv := httptest.NewServer(w.handler())
	defer srv.Close()
	do := func(method, path string) (int, []byte) {
		req, _ := http.NewRequest(method, srv.URL+path, nil)
		req.SetBasicAuth("admin", "web")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		body, _ := io.ReadAll(r.Body)
		return r.StatusCode, body
	}
	if c, _ := do("GET", "/api/backups.zip"); c != 404 {
		t.Fatalf("leeres ZIP: %d", c)
	}
	if c, body := do("POST", "/api/devices/"+tMAC+"/backup"); c != 200 || !strings.Contains(string(body), `"changed":true`) {
		t.Fatalf("sichern: %d %s", c, body)
	}
	id := b.versions(tMAC)[0]
	file := "/api/backups/" + tMAC + "/" + id
	for _, p := range []string{file, file + "/diff", "/api/backups.zip"} {
		if c, _ := do("GET", p); c != http.StatusForbidden {
			t.Fatalf("%s ohne Web-Passwort: %d", p, c)
		}
	}
	w.cfg.Get().WebPassword = "web"
	if c, body := do("GET", file); c != 200 || !strings.Contains(string(body), "auto_off_delay") {
		t.Fatalf("Download: %d", c)
	}
	if c, body := do("GET", file+"/diff"); c != 200 || !strings.Contains(string(body), `"first":true`) {
		t.Fatalf("Diff: %d %s", c, body)
	}
	c, body := do("GET", "/api/backups.zip")
	if zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body))); c != 200 || err != nil || len(zr.File) != 1 {
		t.Fatalf("ZIP: %d %v", c, err)
	}
	for _, p := range []string{"/api/backups/" + tMAC + "/..%2f..%2fsettings", "/api/backups/..%2f" + tMAC + "/" + id, "/api/backups/" + tMAC + "/20200101-000000"} {
		if c, _ := do("GET", p); c != 404 {
			t.Fatalf("%s: %d", p, c)
		}
	}
	// Gerät vergessen: Sicherung bleibt gelistet, bis sie gelöscht wird
	if c, _ := do("DELETE", "/api/devices/"+tMAC); c != 204 {
		t.Fatal(c)
	}
	if _, body := do("GET", "/api/backups"); !strings.Contains(string(body), `"known":false`) {
		t.Fatalf("Liste: %s", body)
	}
	if c, _ := do("DELETE", "/api/backups/"+tMAC); c != 204 || len(b.versions(tMAC)) != 0 {
		t.Fatalf("löschen: %d", c)
	}
}
