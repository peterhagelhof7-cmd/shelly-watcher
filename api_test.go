package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestActionPath(t *testing.T) {
	sw := &Component{Kind: "switch", ID: 1, On: ptr(true)}
	li := &Component{Kind: "light", ID: 0, On: ptr(false)}
	col := &Component{Kind: "light", ID: 0, On: ptr(false), Values: []Value{{"Modus", "color", ""}}}
	co := &Component{Kind: "cover", ID: 0}
	for _, c := range []struct {
		gen   int
		model string
		comp  *Component
		a     actionReq
		want  string
	}{
		{2, "", sw, actionReq{Action: "toggle"}, "/rpc/Switch.Set?id=1&on=false"},
		{2, "", sw, actionReq{Action: "on", Seconds: 30}, "/rpc/Switch.Set?id=1&on=true&toggle_after=30"},
		{1, "SHSW-25", sw, actionReq{Action: "off", Seconds: 5}, "/relay/1?timer=5&turn=off"},
		{3, "", li, actionReq{Action: "brightness", Value: ptr(40)}, "/rpc/Light.Set?brightness=40&id=0&on=true"},
		{1, "SHDM-2", li, actionReq{Action: "toggle"}, "/light/0?turn=on"},
		{1, "SHRGBW2", col, actionReq{Action: "brightness", Value: ptr(40)}, "/color/0?gain=40&turn=on"},
		{2, "", co, actionReq{Action: "position", Value: ptr(0)}, "/rpc/Cover.GoToPosition?id=0&pos=0"},
		{2, "", co, actionReq{Action: "stop"}, "/rpc/Cover.Stop?id=0"},
		{1, "SHSW-25", co, actionReq{Action: "position", Value: ptr(70)}, "/roller/0?go=to_pos&roller_pos=70"},
	} {
		if got, err := actionPath(c.gen, c.model, c.comp, c.a); err != nil || got != c.want {
			t.Errorf("%+v: %s (%v), erwartet %s", c.a, got, err, c.want)
		}
	}
}

func TestAPIv1(t *testing.T) {
	var mu sync.Mutex
	on, calls := false, 0
	mux := http.NewServeMux()
	mux.HandleFunc("/shelly", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":"x","mac":"%s","model":"SNSW-001X16EU","gen":2,"ver":"1.4.4","app":"Plus1","auth_en":false}`, tMAC)
	})
	mux.HandleFunc("/rpc/Shelly.GetStatus", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, `{"switch:0":{"id":0,"output":%v,"apower":5},"input:0":{"id":0,"state":false},"sys":{"uptime":5}}`, on)
	})
	mux.HandleFunc("/rpc/Switch.Set", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		on = r.URL.Query().Get("on") == "true"
		calls++
		fmt.Fprint(w, `{"was_on":false}`)
	})
	dev := httptest.NewServer(mux)
	defer dev.Close()

	rt := testConfig("")
	rt.Get().WebPassword = "web" // die API darf davon nicht abhängen
	st := newStore(rt)
	pr := newProber(rt, st)
	d, err := pr.probe(t.Context(), host(dev))
	if err != nil {
		t.Fatal(err)
	}
	st.apply(d, "scan")
	w := &Web{cfg: rt, st: st, pr: pr, sc: newScanner(rt, pr), hist: newHistory(rt), bk: newBackups(rt, st, pr)}
	srv := httptest.NewServer(w.handler())
	defer srv.Close()
	key, basic := "", false
	do := func(method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		if basic {
			req.SetBasicAuth("admin", "web")
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	expect := func(what string, got, want int) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: %d statt %d", what, got, want)
		}
	}
	c, _ := do("GET", "/api/v1/summary", "")
	expect("ohne eingerichteten Schlüssel", c, 403)
	c, _ = do("POST", "/api/settings/apikey", "")
	expect("Schlüssel ohne Anmeldung erzeugen", c, 401)
	basic = true
	c, body := do("POST", "/api/settings/apikey", "")
	expect("Schlüssel erzeugen", c, 200)
	basic = false
	k := strings.Split(body, `"`)[3]
	if _, b := do("GET", "/api/v1/summary", ""); strings.Contains(b, "counts") {
		t.Fatal("Lesen ohne Schlüssel")
	}
	key = "falsch"
	c, _ = do("GET", "/api/v1/devices", "")
	expect("falscher Schlüssel", c, 401)
	key = k
	c, body = do("GET", "/api/v1/summary", "")
	if c != 200 || !strings.Contains(body, `"online":1`) {
		t.Fatalf("summary: %d %s", c, body)
	}
	c, body = do("GET", "/api/v1/devices", "")
	if c != 200 || !strings.Contains(body, `"actions":["on","off","toggle"]`) {
		t.Fatalf("devices: %d %s", c, body)
	}
	for _, p := range []string{"/api/settings", "/api/devices", "/api/backups"} { // Schlüssel gilt nur für v1
		c, _ = do("GET", p, "")
		expect(p+" mit API-Schlüssel", c, 401)
	}
	act := "/api/v1/devices/" + tMAC + "/action"
	c, _ = do("POST", act, `{"component":"switch:0","action":"on"}`)
	expect("Aktion ohne Freigabe", c, 403)
	rt.Get().APIActions = true
	c, body = do("POST", act, `{"component":"switch:0","action":"toggle"}`)
	if c != 200 || !strings.Contains(body, `"on":true`) || !on || calls != 1 {
		t.Fatalf("schalten: %d %s", c, body)
	}
	for _, b := range []string{`{"component":"switch:0","action":"open"}`, `{"component":"input:0","action":"on"}`, `{"component":"switch:9","action":"on"}`,
		`{"component":"switch:0","action":"on","seconds":-1}`, `{"action":"format"}`, `x`} {
		c, _ = do("POST", act, b)
		expect(b, c, 400)
	}
	// geschütztes Shelly bei offener Oberfläche
	st.devs[tMAC].AuthEnable, rt.Get().WebPassword = true, ""
	c, _ = do("POST", act, `{"component":"switch:0","action":"on"}`)
	expect("geschütztes Gerät, offene Oberfläche", c, 403)
	if calls != 1 {
		t.Fatalf("%d Schaltbefehle", calls)
	}
	c, _ = do("DELETE", "/api/settings/apikey", "")
	expect("Schlüssel löschen", c, 204)
	c, _ = do("GET", "/api/v1/summary", "")
	expect("nach dem Löschen", c, 403)
}
