package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/websocket"
)

func testConfig(pass string) *Runtime {
	return newRuntime(&Config{
		HTTPTimeout: 2 * time.Second, ShellyUser: "admin", ShellyPassword: pass,
		OfflineAfter: time.Minute, SleepyOfflineAfter: time.Hour, offlineFromEnv: true,
		ScanInterval: 15 * time.Minute, PollInterval: time.Minute, WebUser: "admin",
		WifiGood: -67, WifiOK: -79, Backup: true, BackupKeep: 10, History: true, HistoryDays: 365,
	}, "")
}

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// RFC 7616 Abschnitt 3.9.1, SHA-256-Beispiel.
func TestDigestRFC7616(t *testing.T) {
	c := digestChallenge{Realm: "http-auth@example.org", Qop: "auth, auth-int", Algorithm: "SHA-256",
		Nonce: "7ypf/xlj9XXwfDPEoM4URrv/xwf94BcCAzFZH4GiTo0v", Opaque: "FQhe/qaU925kfnzjCev0ciny7QMkPqMAFRtzCUYo5tdS"}
	h := c.authorization("Mufasa", "Circle of Life", "GET", "/dir/index.html", "f2/wE4q74E6zIJEtWaHKaf5wv/H5QzzpXusqGemxURZJ", 1)
	want := `response="753927fa0e85d155564e2e272a28d1802ca10daf4496794697cf8db5856cb6c1"`
	if !strings.Contains(h, want) {
		t.Fatalf("falsche Digest-Antwort:\n%s", h)
	}
	p, ok := parseDigest(`Digest qop="auth", realm="shellyplus1pm-a8032ab12345", nonce="60dc59c6", algorithm=SHA-256`)
	if !ok || p.Realm != "shellyplus1pm-a8032ab12345" || p.Nonce != "60dc59c6" || p.Algorithm != "SHA-256" || p.Qop != "auth" {
		t.Fatalf("parseDigest: %+v", p)
	}
}

func TestGen1Version(t *testing.T) {
	for in, want := range map[string]string{
		"20230913-112003/v1.14.0-gcb84623":     "1.14.0",
		"20210115-103659/v1.9.4@e2732e05":      "1.9.4",
		"20220209-093700/v1.11.8-rc1-g1b4e8b1": "1.11.8-rc1",
		"":                                     "",
	} {
		if got := gen1Version(in); got != want {
			t.Errorf("gen1Version(%q) = %q, will %q", in, got, want)
		}
	}
}

// fakeGen1 simuliert ein Shelly 1 mit Basic-Auth (Benutzer admin/geheim).
func fakeGen1(t *testing.T, auth bool) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/shelly", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"type":"SHSW-1","mac":"E8DB84AABBCC","auth":%v,"fw":"20230913-112003/v1.14.0-gcb84623","discoverable":false,"longid":1,"num_outputs":1}`, auth)
	})
	protected := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if u, p, _ := r.BasicAuth(); auth && (u != "admin" || p != "geheim") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/settings", protected(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"name":"Flurlicht","device":{"type":"SHSW-1","mac":"E8DB84AABBCC","hostname":"shelly1-AABBCC"},"fw":"20230913-112003/v1.14.0-gcb84623","relays":[{"name":"Deckenlampe"}]}`)
	}))
	mux.HandleFunc("/status", protected(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"wifi_sta":{"connected":true,"ssid":"Haus","ip":"192.168.1.20","rssi":-61},"cloud":{"enabled":true,"connected":false},
			"relays":[{"ison":true,"has_timer":false,"overpower":false,"source":"input"}],
			"meters":[{"power":42.5,"overpower":0,"is_valid":true,"counters":[1,2,3],"total":600000}],
			"inputs":[{"input":1,"event":"","event_cnt":0}],"temperature":51.3,
			"update":{"status":"pending","has_update":true,"new_version":"20240101-000000/v1.14.1-gabcdef0","old_version":"20230913-112003/v1.14.0-gcb84623","beta_version":"20230913-112003/v1.14.0-gcb84623"},"uptime":3600}`)
	}))
	return httptest.NewServer(mux)
}

// fakeGen2 simuliert ein Shelly Plus 1PM mit Digest-Auth (SHA-256), geprüft
// mit einer unabhängigen Implementierung.
func fakeGen2(t *testing.T, auth bool) *httptest.Server {
	const realm, nonce = "shellyplus1pm-a8032ab12345", "6544fc2e"
	mux := http.NewServeMux()
	mux.HandleFunc("/shelly", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"name":"Garage","id":"shellyplus1pm-a8032ab12345","mac":"A8032AB12345","slot":0,"model":"SNSW-001P16EU","gen":2,"fw_id":"20241011-114455/1.4.4-g6d2a586","ver":"1.4.4","app":"Plus1PM","auth_en":%v,"auth_domain":null}`, auth)
	})
	mux.HandleFunc("/rpc/Shelly.GetStatus", func(w http.ResponseWriter, r *http.Request) {
		if auth {
			f := map[string]string{}
			h := r.Header.Get("Authorization")
			for _, kv := range splitParams(strings.TrimPrefix(h, "Digest ")) {
				k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
				f[k] = strings.Trim(v, `"`)
			}
			ha1 := sha("admin:" + realm + ":geheim")
			ha2 := sha("GET:" + r.URL.Path)
			if f["response"] == "" || f["response"] != sha(ha1+":"+nonce+":"+f["nc"]+":"+f["cnonce"]+":auth:"+ha2) {
				w.Header().Set("WWW-Authenticate", `Digest qop="auth", realm="`+realm+`", nonce="`+nonce+`", algorithm=SHA-256`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		fmt.Fprint(w, `{"switch:0":{"id":0,"source":"init","output":true,"apower":12.3,"voltage":230.1,"current":0.054,"aenergy":{"total":12345.6,"by_minute":[1,2,3],"minute_ts":1},"temperature":{"tC":45.2,"tF":113.4}},
			"input:0":{"id":0,"state":false},"eth":{"ip":null},"sys":{"mac":"A8032AB12345","uptime":7200,"available_updates":{"beta":{"version":"1.5.0-beta1"},"stable":{"version":"1.4.5"}}},
			"wifi":{"sta_ip":"192.168.1.30","status":"got ip","ssid":"Haus","rssi":-55},"cloud":{"connected":true}}`)
	})
	mux.HandleFunc("/rpc/Shelly.GetConfig", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"switch:0":{"id":0,"name":"Torantrieb"},"input:0":{"id":0,"name":null},"cloud":{"enable":true,"server":"shelly-103-eu.shelly.cloud:6022/jrpc"},"sys":{"device":{"name":"Garage"}}}`)
	})
	return httptest.NewServer(mux)
}

func host(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

func TestProbeGen1(t *testing.T) {
	srv := fakeGen1(t, true)
	defer srv.Close()

	// ohne Passwort: Modell + Firmware trotzdem erfasst
	d, err := newProber(testConfig(""), nil).probe(context.Background(), host(srv))
	if err != nil || d.Model != "SHSW-1" || d.FWVersion != "1.14.0" || d.AuthStatus != "missing" || d.Gen != 1 {
		t.Fatalf("ohne Passwort: %+v %v", d, err)
	}
	// falsches Passwort
	d, _ = newProber(testConfig("falsch"), nil).probe(context.Background(), host(srv))
	if d.AuthStatus != "failed" || d.FWVersion != "1.14.0" {
		t.Fatalf("falsches Passwort: %+v", d)
	}
	// richtiges Passwort: alle Details
	d, err = newProber(testConfig("geheim"), nil).probe(context.Background(), host(srv))
	if err != nil || d.AuthStatus != "ok" || d.Name != "Flurlicht" || d.ID != "shelly1-AABBCC" ||
		d.FWStable != "1.14.1" || d.FWBeta != "" || d.RSSI == nil || *d.RSSI != -61 || d.SSID != "Haus" {
		t.Fatalf("mit Passwort: %+v %v", d, err)
	}
}

func TestProbeGen2Digest(t *testing.T) {
	srv := fakeGen2(t, true)
	defer srv.Close()
	d, err := newProber(testConfig(""), nil).probe(context.Background(), host(srv))
	if err != nil || d.AuthStatus != "missing" || d.FWVersion != "1.4.4" || d.Model != "SNSW-001P16EU" {
		t.Fatalf("ohne Passwort: %+v %v", d, err)
	}
	d, _ = newProber(testConfig("falsch"), nil).probe(context.Background(), host(srv))
	if d.AuthStatus != "failed" {
		t.Fatalf("falsches Passwort: %+v", d)
	}
	d, err = newProber(testConfig("geheim"), nil).probe(context.Background(), host(srv))
	if err != nil || d.AuthStatus != "ok" || d.FWStable != "1.4.5" || d.FWBeta != "1.5.0-beta1" ||
		d.Uptime != 7200 || d.Cloud == nil || !*d.Cloud || d.Name != "Garage" || d.Gen != 2 {
		t.Fatalf("mit Passwort: %+v %v", d, err)
	}
	st := newStore(testConfig(""))
	st.apply(d, "scan")
	l := st.list()
	if len(l) != 1 || l[0].ModelName != "Shelly Plus 1PM" || l[0].Status != "online" {
		t.Fatalf("Store: %+v", l)
	}
}

func TestProbeNotShelly(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := newProber(testConfig(""), nil).probe(context.Background(), host(srv)); err != errNotShelly {
		t.Fatalf("404 sollte errNotShelly sein: %v", err)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>DSM</html>") }))
	defer srv2.Close()
	if _, err := newProber(testConfig(""), nil).probe(context.Background(), host(srv2)); err != errNotShelly {
		t.Fatalf("HTML sollte errNotShelly sein: %v", err)
	}
}

func TestCoIoTParse(t *testing.T) {
	// CoAP: Ver 1, NON, TKL 0, Code 0.30, MsgID; Option 3332 (Delta 3332 = 14-ext: 3332-269=3063=0x0BF7)
	val := "SHHT-1#E8DB84AABBCC#2"
	pkt := []byte{0x50, 0x1e, 0x12, 0x34, 0xE0 | 13, 0x0B, 0xF7, byte(len(val) - 13)}
	pkt = append(pkt, val...)
	pkt = append(pkt, 0xff, '{', '}')
	typ, mac, ok := parseCoIoT(pkt)
	if !ok || typ != "SHHT-1" || mac != "E8DB84AABBCC" {
		t.Fatalf("parseCoIoT: %q %q %v", typ, mac, ok)
	}
	if _, _, ok := parseCoIoT([]byte{0x50, 0x1e}); ok {
		t.Fatal("zu kurzes Paket akzeptiert")
	}
}

func TestMDNSParse(t *testing.T) {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: true, Authoritative: true})
	b.StartAnswers()
	hdr := func(n string, typ dnsmessage.Type) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(n), Type: typ, Class: dnsmessage.ClassINET, TTL: 120}
	}
	b.PTRResource(hdr("_shelly._tcp.local.", dnsmessage.TypePTR), dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("shellyplus1pm-a8032ab12345._shelly._tcp.local.")})
	b.StartAdditionals()
	b.AResource(hdr("shellyplus1pm-a8032ab12345.local.", dnsmessage.TypeA), dnsmessage.AResource{A: [4]byte{192, 168, 1, 30}})
	msg, _ := b.Finish()
	got := parseMDNSResponse(msg, netip.MustParseAddr("192.168.1.30"))
	if len(got) != 1 || got[0].String() != "192.168.1.30" {
		t.Fatalf("mDNS Shelly: %v", got)
	}
	// Fremdgerät (Drucker) ignorieren
	b = dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: true})
	b.StartAnswers()
	b.PTRResource(hdr("_http._tcp.local.", dnsmessage.TypePTR), dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("Drucker._http._tcp.local.")})
	msg, _ = b.Finish()
	if got := parseMDNSResponse(msg, netip.MustParseAddr("192.168.1.9")); len(got) != 0 {
		t.Fatalf("Drucker als Shelly erkannt: %v", got)
	}
}

func TestStoreHint(t *testing.T) {
	st := newStore(testConfig(""))
	st.hint(&Device{MAC: "AABBCC", IP: "1.2.3.4", Model: "SHHT-1"}, "coiot")
	if len(st.list()) != 0 {
		t.Fatal("Kurz-MAC darf kein Gerät anlegen")
	}
	st.hint(&Device{MAC: "E8DB84AABBCC", IP: "1.2.3.4", Gen: 1, Model: "SHHT-1"}, "coiot")
	l := st.list()
	if len(l) != 1 || !l[0].Sleepy || l[0].ModelName != "Shelly H&T" {
		t.Fatalf("Hinweis: %+v", l)
	}
	st.hint(&Device{MAC: "AABBCC", IP: "1.2.3.5"}, "coiot")
	if l = st.list(); l[0].IP != "1.2.3.5" {
		t.Fatalf("Kurz-MAC sollte bekanntes Gerät aktualisieren: %+v", l)
	}
}

// Ein schlafendes Plus H&T meldet sich per Outbound WebSocket, mit Passwort.
func TestOutboundWS(t *testing.T) {
	cfg := testConfig("geheim")
	st := newStore(cfg)
	w := &Web{cfg: cfg, st: st, sc: newScanner(cfg, nil)}
	srv := httptest.NewServer(w.handler())
	defer srv.Close()

	ws, err := websocket.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", "", "http://shelly")
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	const realm = "shellyplusht-08b61fcd1234"
	for i := 0; i < 4; i++ {
		var req map[string]any
		if err := websocket.JSON.Receive(ws, &req); err != nil {
			t.Fatal(err)
		}
		id := req["id"]
		a, _ := req["auth"].(map[string]any)
		if a == nil {
			msg, _ := json.Marshal(map[string]any{"auth_type": "digest", "nonce": 1625038762, "nc": 1, "realm": realm, "algorithm": "SHA-256"})
			websocket.JSON.Send(ws, map[string]any{"id": id, "src": realm, "error": map[string]any{"code": 401, "message": string(msg)}})
			continue
		}
		ha1 := sha("admin:" + realm + ":geheim")
		want := sha(fmt.Sprintf("%s:1625038762:1:%.0f:auth:%s", ha1, a["cnonce"].(float64), sha("dummy_method:dummy_uri")))
		if a["response"] != want {
			t.Fatalf("falsche RPC-Auth: %v", a)
		}
		switch req["method"] {
		case "Shelly.GetDeviceInfo":
			websocket.JSON.Send(ws, map[string]any{"id": id, "src": realm, "result": map[string]any{
				"id": realm, "mac": "08B61FCD1234", "model": "SNSN-0013A", "gen": 2, "fw_id": "20241011-114455/1.4.4-g6d2a586",
				"ver": "1.4.4", "app": "PlusHT", "auth_en": true}})
		case "Shelly.GetStatus":
			websocket.JSON.Send(ws, map[string]any{"id": id, "src": realm, "result": map[string]any{
				"devicepower:0": map[string]any{"battery": map[string]any{"V": 5.9, "percent": 87}},
				"sys":           map[string]any{"uptime": 3, "available_updates": map[string]any{}}}})
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if l := st.list(); len(l) == 1 && l[0].Battery != nil {
			d := l[0]
			if d.Model != "SNSN-0013A" || d.FWVersion != "1.4.4" || !d.Sleepy || *d.Battery != 87 || d.AuthStatus != "ok" || d.ModelName != "Shelly Plus H&T" {
				t.Fatalf("WS-Gerät: %+v", d)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("Gerät nicht per WebSocket erfasst: %+v", st.list())
}

func TestHosts(t *testing.T) {
	n := 0
	for range hosts(netip.MustParsePrefix("192.168.1.0/24")) {
		n++
	}
	if n != 254 {
		t.Fatalf("/24 sollte 254 Hosts haben, nicht %d", n)
	}
	n = 0
	for range hosts(netip.MustParsePrefix("192.168.1.7/32")) {
		n++
	}
	if n != 1 {
		t.Fatalf("/32: %d", n)
	}
}

func TestCmpVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.14.0", "1.9.4", 1}, {"1.4.4", "1.4.5", -1}, {"1.5.0-beta1", "1.5.0", -1},
		{"1.5.0", "1.4.9", 1}, {"1.2", "1.2.0", 0}, {"", "0.1", -1}, {"1.11.8-rc1", "1.11.8-rc2", -1},
	} {
		if got := cmpVersion(c.a, c.b); got != c.want {
			t.Errorf("cmpVersion(%q, %q) = %d, will %d", c.a, c.b, got, c.want)
		}
	}
}

func TestAssessFirmware(t *testing.T) {
	ref := &FWRef{gen1: map[string]string{"SHSW-1": "1.14.0"}}
	devs := []Device{
		{MAC: "1", Gen: 1, Model: "SHSW-1", FWVersion: "1.12.1"},                          // Shelly-Liste
		{MAC: "2", Gen: 2, Model: "SNSW-001P16EU", FWVersion: "1.3.3"},                    // Netzvergleich
		{MAC: "3", Gen: 2, Model: "SNSW-001P16EU", FWVersion: "1.4.4"},                    // aktuell
		{MAC: "4", Gen: 3, Model: "S3SW-001X16EU", FWVersion: "1.5.0", FWStable: "1.6.1"}, // laut Gerät
		{MAC: "5", Gen: 2, Model: "SNSW-001P16EU", FWVersion: "1.5.0-beta2"},              // Beta zählt nicht als Referenz
	}
	assessFirmware(devs, ref)
	want := []struct {
		out    bool
		latest string
		src    string
	}{{true, "1.14.0", "shelly"}, {true, "1.4.4", "netz"}, {false, "", ""}, {true, "1.6.1", "gerät"}, {false, "", ""}}
	for i, w := range want {
		d := devs[i]
		if d.Outdated != w.out || d.FWLatest != w.latest || d.FWLatestSrc != w.src {
			t.Errorf("Gerät %s: outdated=%v latest=%q src=%q, will %+v", d.MAC, d.Outdated, d.FWLatest, d.FWLatestSrc, w)
		}
	}
}

// DHCP-Wechsel: Geräte bleiben über die MAC derselbe Eintrag, eine IP gehört
// immer nur einem Gerät – über apply (Abfrage) wie über hint (CoIoT).
func TestIPChange(t *testing.T) {
	st := newStore(testConfig(""))
	ipOf := func() map[string]string {
		m := map[string]string{}
		for _, d := range st.list() {
			m[d.MAC] = d.IP
		}
		return m
	}
	st.apply(&Device{MAC: "AAAAAAAAAAAA", IP: "10.0.0.10", Model: "SHSW-1", Name: "Flur", FWVersion: "1.14.0"}, "scan")
	first := st.list()[0].FirstSee

	// A zieht nach .11 um: gleicher Eintrag, Name/Firstseen bleiben
	st.apply(&Device{MAC: "aa:aa:aa:aa:aa:aa", IP: "10.0.0.11", FWVersion: "1.14.0"}, "mdns")
	l := st.list()
	if len(l) != 1 || l[0].IP != "10.0.0.11" || l[0].Name != "Flur" || !l[0].FirstSee.Equal(first) ||
		strings.Join(l[0].Sources, ",") != "mdns,scan" {
		t.Fatalf("nach IP-Wechsel: %+v", l)
	}
	// B bekommt die alte IP von A
	st.apply(&Device{MAC: "BBBBBBBBBBBB", IP: "10.0.0.10"}, "scan")
	if m := ipOf(); len(m) != 2 || m["AAAAAAAAAAAA"] != "10.0.0.11" || m["BBBBBBBBBBBB"] != "10.0.0.10" {
		t.Fatalf("alte IP neu vergeben: %v", m)
	}
	// C übernimmt per Abfrage die IP von A -> A verliert sie (bis es wiedergefunden wird)
	st.apply(&Device{MAC: "CCCCCCCCCCCC", IP: "10.0.0.11"}, "scan")
	if m := ipOf(); m["AAAAAAAAAAAA"] != "" || m["CCCCCCCCCCCC"] != "10.0.0.11" {
		t.Fatalf("IP doppelt nach apply: %v", m)
	}
	// A meldet sich per CoIoT (Kurz-MAC) unter der IP von B -> B verliert sie
	st.hint(&Device{MAC: "AAAAAA", IP: "10.0.0.10"}, "coiot")
	if m := ipOf(); m["AAAAAAAAAAAA"] != "10.0.0.10" || m["BBBBBBBBBBBB"] != "" {
		t.Fatalf("IP doppelt nach CoIoT-Hinweis: %v", m)
	}
	if len(st.list()) != 3 {
		t.Fatalf("es dürfen keine neuen Einträge entstehen: %+v", st.list())
	}
}

// Verlust beim Poll löst genau einmal pro Übergang eine Neusuche aus.
func TestLostTriggersRediscovery(t *testing.T) {
	srv := fakeGen1(t, false)
	ip := host(srv)
	cfg := testConfig("")
	st := newStore(cfg)
	pr := newProber(cfg, st)
	var lost []string
	pr.lost = func(ip string) { lost = append(lost, ip) }
	ctx := context.Background()

	pr.handle(ctx, probeReq{ip, "scan"})
	if st.macAt(ip) != "E8DB84AABBCC" || len(lost) != 0 {
		t.Fatalf("Erstfund: mac=%q lost=%v", st.macAt(ip), lost)
	}
	srv.Close() // Gerät weg (DHCP-Wechsel oder aus)

	pr.handle(ctx, probeReq{ip, "coiot"}) // schlafendes Gerät: kein Verlust
	if len(lost) != 0 {
		t.Fatalf("Abfrage nach CoIoT darf keine Neusuche auslösen: %v", lost)
	}
	st.apply(&Device{MAC: "E8DB84AABBCC", IP: ip}, "scan") // wieder ok
	pr.handle(ctx, probeReq{ip, "poll"})
	pr.handle(ctx, probeReq{ip, "poll"})
	pr.handle(ctx, probeReq{ip, "poll"})
	if len(lost) != 1 || lost[0] != ip {
		t.Fatalf("Neusuche sollte genau einmal ausgelöst werden: %v", lost)
	}
	if l := st.list(); len(l) != 1 || l[0].LastErr == "" {
		t.Fatalf("Gerät muss mit Fehlervermerk erhalten bleiben: %+v", l)
	}
}

// Unter der IP eines bekannten Geräts antwortet plötzlich ein anderes Shelly.
func TestOtherDeviceAtKnownIP(t *testing.T) {
	srv := fakeGen1(t, false) // MAC E8DB84AABBCC
	defer srv.Close()
	ip := host(srv)
	cfg := testConfig("")
	st := newStore(cfg)
	pr := newProber(cfg, st)
	var lost []string
	pr.lost = func(ip string) { lost = append(lost, ip) }
	st.apply(&Device{MAC: "111111111111", IP: ip, Model: "SNSW-001P16EU"}, "scan")

	pr.handle(context.Background(), probeReq{ip, "poll"})
	m := map[string]string{}
	for _, d := range st.list() {
		m[d.MAC] = d.IP
	}
	if len(lost) != 1 || m["111111111111"] != "" || m["E8DB84AABBCC"] != ip {
		t.Fatalf("lost=%v ips=%v", lost, m)
	}
}

func TestRediscovererThrottle(t *testing.T) {
	runs := make(chan struct{}, 10)
	r := &rediscoverer{gap: time.Hour, run: func() { runs <- struct{}{} }}
	r.trigger("a")
	r.trigger("b")
	r.trigger("c")
	time.Sleep(50 * time.Millisecond)
	if len(runs) != 1 {
		t.Fatalf("Neusuche %d-mal statt einmal", len(runs))
	}
}

func findComp(t *testing.T, d *Detail, kind string, id int) Component {
	t.Helper()
	if d == nil {
		t.Fatal("kein Detail")
	}
	for _, c := range d.Components {
		if c.Kind == kind && c.ID == id {
			return c
		}
	}
	t.Fatalf("Komponente %s:%d fehlt in %+v", kind, id, d.Components)
	return Component{}
}

func val(c Component, label string) any {
	for _, v := range c.Values {
		if v.Label == label {
			return v.V
		}
	}
	return nil
}

func TestDetailGen2(t *testing.T) {
	srv := fakeGen2(t, false)
	defer srv.Close()
	d, err := newProber(testConfig(""), nil).probeFull(context.Background(), host(srv), true)
	if err != nil {
		t.Fatal(err)
	}
	sw := findComp(t, d.Detail, "switch", 0)
	if sw.On == nil || !*sw.On || sw.Name != "Torantrieb" || val(sw, "Leistung") != 12.3 ||
		val(sw, "Energie gesamt") != 12.346 || val(sw, "Temperatur") != 45.2 || val(sw, "tF") != nil {
		t.Fatalf("switch:0 = %+v", sw)
	}
	for _, v := range sw.Values {
		if strings.Contains(v.Label, "minute") || v.Label == "source" {
			t.Fatalf("Rauschen nicht gefiltert: %+v", v)
		}
	}
	in := findComp(t, d.Detail, "input", 0)
	if in.On == nil || *in.On {
		t.Fatalf("input:0 = %+v", in)
	}
	for _, c := range d.Detail.Components {
		if c.Kind == "eth" || c.Kind == "wifi" || c.Kind == "sys" || c.Kind == "cloud" {
			t.Fatalf("Systemkomponente als Kanal: %+v", c)
		}
	}
	if d.Detail.CloudSrv != "shelly-103-eu.shelly.cloud:6022/jrpc" || d.Detail.CloudOn == nil || !*d.Detail.CloudOn ||
		d.Detail.CloudConn == nil || !*d.Detail.CloudConn {
		t.Fatalf("Cloud: %+v", d.Detail)
	}
	if d.Wired {
		t.Fatal("WLAN-Gerät als LAN erkannt")
	}

	// Poll (ohne Config) darf Namen und Cloud-Server nicht verlieren
	st := newStore(testConfig(""))
	st.apply(d, "scan")
	d2, _ := newProber(testConfig(""), nil).probe(context.Background(), host(srv))
	if d2.Detail.CloudSrv != "" {
		t.Fatal("Poll sollte keine Config lesen")
	}
	st.apply(d2, "poll")
	got, _ := st.get(d.MAC)
	if findComp(t, got.Detail, "switch", 0).Name != "Torantrieb" || got.Detail.CloudSrv == "" {
		t.Fatalf("Namen/Server nach Poll verloren: %+v", got.Detail)
	}
	if l := st.list(); l[0].Detail != nil {
		t.Fatal("Übersicht soll keine Messwerte mitschicken")
	}
}

func TestDetailGen1(t *testing.T) {
	srv := fakeGen1(t, false)
	defer srv.Close()
	d, err := newProber(testConfig(""), nil).probe(context.Background(), host(srv))
	if err != nil {
		t.Fatal(err)
	}
	sw := findComp(t, d.Detail, "switch", 0)
	// meters.total ist in Wattminuten: 600000 Wmin = 10 kWh
	if sw.On == nil || !*sw.On || sw.Name != "Deckenlampe" || val(sw, "Leistung") != 42.5 || val(sw, "Energie gesamt") != 10.0 {
		t.Fatalf("Relais: %+v", sw)
	}
	in := findComp(t, d.Detail, "input", 0)
	if in.On == nil || !*in.On {
		t.Fatalf("Eingang: %+v", in)
	}
	if val(findComp(t, d.Detail, "sensor", 0), "Gerätetemperatur") != 51.3 {
		t.Fatalf("Sensor: %+v", d.Detail.Components)
	}
	if d.Detail.CloudOn == nil || !*d.Detail.CloudOn || *d.Detail.CloudConn {
		t.Fatalf("Cloud: %+v", d.Detail)
	}
}

func TestDetailEM3Phases(t *testing.T) {
	raw := json.RawMessage(`{"em:0":{"id":0,"a_current":1.2,"a_voltage":231.4,"a_act_power":250,"b_act_power":-80,"total_act_power":170},
		"emdata:0":{"id":0,"total_act":123456,"total_act_ret":7890},"sys":{"uptime":5}}`)
	cs := gen2Components(raw)
	em := cs[0]
	if em.Kind != "em" || val(em, "L1 Spannung") != 231.4 || val(em, "L2 Wirkleistung") != -80.0 || val(em, "Gesamtleistung") != 170.0 {
		t.Fatalf("em:0 = %+v", em)
	}
	if val(cs[1], "Energie gesamt") != 123.456 || val(cs[1], "Einspeisung gesamt") != 7.89 {
		t.Fatalf("emdata:0 = %+v", cs[1])
	}
}

func TestDeviceAPI(t *testing.T) {
	srv := fakeGen2(t, false)
	defer srv.Close()
	cfg := testConfig("")
	st := newStore(cfg)
	pr := newProber(cfg, st)
	d, _ := pr.probe(context.Background(), host(srv))
	st.apply(d, "scan")
	web := httptest.NewServer((&Web{cfg: cfg, st: st, pr: pr, sc: newScanner(cfg, pr)}).handler())
	defer web.Close()

	resp, err := http.Get(web.URL + "/api/devices/a8:03:2a:b1:23:45")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Device
		LiveError string `json:"live_error"`
	}
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if got.LiveError != "" || got.Detail == nil || got.Detail.CloudSrv == "" || findComp(t, got.Detail, "switch", 0).Name != "Torantrieb" {
		t.Fatalf("Detail-API: %+v", got)
	}
	if r, _ := http.Get(web.URL + "/api/devices/000000000000"); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unbekanntes Gerät: %d", r.StatusCode)
	}
}

func TestValueOrder(t *testing.T) {
	cs := gen2Components(json.RawMessage(`{"switch:0":{"aenergy":{"total":1000},"voltage":230,"apower":5,"temperature":{"tC":40},"current":0.1}}`))
	var got []string
	for _, v := range cs[0].Values {
		got = append(got, v.Label)
	}
	if want := "Leistung,Spannung,Strom,Energie gesamt,Temperatur"; strings.Join(got, ",") != want {
		t.Fatalf("Reihenfolge %v, will %s", got, want)
	}
}

func putSettings(t *testing.T, url, body string, auth ...string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPut, url+"/api/settings", strings.NewReader(body))
	if len(auth) == 2 {
		req.SetBasicAuth(auth[0], auth[1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestSettings(t *testing.T) {
	dir := t.TempDir()
	base := testConfig("env-pw").Get()
	rt := newRuntime(base, dir)
	st := newStore(rt)
	pr := newProber(rt, st)
	srv := httptest.NewServer((&Web{cfg: rt, st: st, pr: pr, sc: newScanner(rt, pr)}).handler())
	defer srv.Close()

	// Werte ändern: greifen sofort
	changed := rt.Changed()
	code, body := putSettings(t, srv.URL, `{"values":{"poll_seconds":30,"scan_cidrs":"192.168.5.0/24, 10.0.0.7","wifi_good":-60,"wifi_ok":-75,"coiot":false},"shelly_password":"neu"}`)
	if code != 200 {
		t.Fatalf("PUT: %d %s", code, body)
	}
	select {
	case <-changed:
	default:
		t.Fatal("Änderung wurde nicht signalisiert")
	}
	c := rt.Get()
	if c.PollInterval != 30*time.Second || len(c.ScanCIDRs) != 2 || c.WifiGood != -60 || c.CoIoT || c.ShellyPassword != "neu" ||
		c.OfflineAfter != 3*30*time.Second+30*time.Second && !c.offlineFromEnv {
		t.Fatalf("Konfiguration: %+v", c)
	}
	if strings.Contains(body, "neu") || strings.Contains(body, "env-pw") {
		t.Fatalf("Passwort darf nie ausgeliefert werden: %s", body)
	}
	if !strings.Contains(body, `"shelly_password":"settings"`) {
		t.Fatalf("Passwort-Herkunft fehlt: %s", body)
	}

	// Ungültiges wird abgelehnt und ändert nichts
	for _, bad := range []string{
		`{"values":{"poll_seconds":2}}`, `{"values":{"scan_cidrs":"10.0.0.0/8"}}`,
		`{"values":{"wifi_good":-80,"wifi_ok":-70}}`, `{"values":{"gibtsnicht":1}}`, `{"values":{"web_user":""}}`,
	} {
		if code, _ := putSettings(t, srv.URL, bad); code != 400 {
			t.Errorf("%s: Code %d, will 400", bad, code)
		}
	}
	if rt.Get().PollInterval != 30*time.Second {
		t.Fatal("ungültige Eingabe hat Werte verändert")
	}

	// Persistenz: neuer Runtime liest settings.json
	rt2 := newRuntime(base, dir)
	rt2.load(false)
	if rt2.Get().PollInterval != 30*time.Second || rt2.Get().ShellyPassword != "neu" {
		t.Fatalf("nicht gespeichert: %+v", rt2.Get())
	}
	// Zurücksetzen eines Feldes und des Passworts
	putSettings(t, srv.URL, `{"values":{"poll_seconds":null},"shelly_password_reset":true}`)
	if rt.Get().PollInterval != time.Minute || rt.Get().ShellyPassword != "env-pw" {
		t.Fatalf("Reset: %+v", rt.Get())
	}

	// Web-Passwort setzen -> Anmeldung nötig, gehasht gespeichert
	putSettings(t, srv.URL, `{"web_password":"geheim123"}`)
	if r, _ := http.Get(srv.URL + "/api/devices"); r.StatusCode != 401 {
		t.Fatalf("ohne Anmeldung: %d", r.StatusCode)
	}
	if r, _ := http.Get(srv.URL + "/healthz"); r.StatusCode != 200 {
		t.Fatal("/healthz muss frei bleiben")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	if strings.Contains(string(raw), "geheim123") || !strings.Contains(string(raw), "pbkdf2-sha256$") {
		t.Fatalf("Web-Passwort nicht gehasht: %s", raw)
	}
	if code, _ := putSettings(t, srv.URL, `{"values":{"debug":true}}`, "admin", "falsch"); code != 401 {
		t.Fatalf("falsches Passwort: %d", code)
	}
	if code, b := putSettings(t, srv.URL, `{"web_password":""}`, "admin", "geheim123"); code != 200 {
		t.Fatalf("mit Passwort: %d %s", code, b)
	}
	if r, _ := http.Get(srv.URL + "/api/devices"); r.StatusCode != 200 {
		t.Fatalf("Schutz sollte aus sein: %d", r.StatusCode)
	}

	// SETTINGS_RESET verwirft alles
	rt3 := newRuntime(base, dir)
	rt3.load(true)
	if _, err := os.Stat(filepath.Join(dir, "settings.json")); !os.IsNotExist(err) || rt3.Get().ShellyPassword != "env-pw" {
		t.Fatal("SETTINGS_RESET wirkt nicht")
	}
}

func TestPasswordHash(t *testing.T) {
	h := hashPassword("pw")
	if !checkPasswordHash(h, "pw") || checkPasswordHash(h, "PW") || checkPasswordHash("kaputt", "pw") || hashPassword("pw") == h {
		t.Fatal("Passwort-Hash fehlerhaft")
	}
}
