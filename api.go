package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Schnittstelle für andere Programme (z.B. home-central) unter /api/v1/.
// Zugang nur mit API-Schlüssel (Header X-API-Key), unabhängig vom
// Web-Passwort. Ohne eingerichteten Schlüssel ist sie aus. Lesen darf jeder
// Schlüssel, Aktionen müssen zusätzlich freigegeben sein. Einstellungen und
// Inhalte der Sicherungen sind hierüber nicht erreichbar.
//
// Die Feldnamen hier sind ein Vertrag nach außen: nur ergänzen, nicht ändern.

func hashAPIKey(k string) string {
	h := sha256.Sum256([]byte(k)) // zufälliger 256-Bit-Schlüssel, braucht kein PBKDF2
	return hex.EncodeToString(h[:])
}

func (w *Web) apiAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		want := w.cfg.Get().APIKeyHash
		if want == "" {
			http.Error(rw, "Die API ist aus. Schlüssel unter Einstellungen → API erzeugen.", http.StatusForbidden)
			return
		}
		key := strings.TrimSpace(r.Header.Get("X-API-Key"))
		if subtle.ConstantTimeCompare([]byte(hashAPIKey(key)), []byte(want)) != 1 {
			http.Error(rw, "API-Schlüssel fehlt oder ist falsch (Header X-API-Key)", http.StatusUnauthorized)
			return
		}
		next(rw, r)
	}
}

func (w *Web) apiRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/summary", w.apiAuth(w.apiSummary))
	mux.HandleFunc("GET /api/v1/devices", w.apiAuth(w.apiDevices))
	mux.HandleFunc("GET /api/v1/devices/{mac}", w.apiAuth(w.apiDevice))
	mux.HandleFunc("GET /api/v1/devices/{mac}/history", w.apiAuth(w.history))
	mux.HandleFunc("GET /api/v1/energy", w.apiAuth(w.energy))
	mux.HandleFunc("POST /api/v1/devices/{mac}/action", w.apiAuth(w.apiAction))
	mux.HandleFunc("POST /api/settings/apikey", w.apiKeyNew)
	mux.HandleFunc("DELETE /api/settings/apikey", w.apiKeyDelete)
}

// ---- Schlüssel verwalten (Einstellungsseite) ----

func (w *Web) apiKeyNew(rw http.ResponseWriter, _ *http.Request) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	key := hex.EncodeToString(b)
	ov, h := w.cfg.Overrides(), hashAPIKey(key)
	ov.APIKeyHash = &h
	if err := w.cfg.set(ov, true); err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(rw, map[string]string{"key": key}) // einziges Mal, gespeichert ist nur der Hash
}

func (w *Web) apiKeyDelete(rw http.ResponseWriter, _ *http.Request) {
	ov, empty := w.cfg.Overrides(), ""
	ov.APIKeyHash = &empty
	if err := w.cfg.set(ov, true); err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

// ---- Lesen ----

type apiComponent struct {
	ID      string   `json:"id"` // z.B. "switch:0"
	Kind    string   `json:"kind"`
	Name    string   `json:"name"`
	On      *bool    `json:"on,omitempty"`
	State   string   `json:"state,omitempty"`
	Values  []Value  `json:"values"`
	Actions []string `json:"actions"`
}

type apiDev struct {
	MAC         string         `json:"mac"`
	Name        string         `json:"name"`
	Model       string         `json:"model"`
	Gen         int            `json:"gen"`
	IP          string         `json:"ip"`
	Status      string         `json:"status"` // online | offline | sleeping
	LastSeen    time.Time      `json:"last_seen"`
	Error       string         `json:"error,omitempty"`
	Auth        string         `json:"auth"` // none | ok | missing | failed
	Firmware    string         `json:"firmware"`
	Outdated    bool           `json:"firmware_outdated"`
	FWLatest    string         `json:"firmware_latest,omitempty"`
	Uptime      int64          `json:"uptime"`
	RSSI        *int           `json:"rssi,omitempty"`
	Wired       bool           `json:"wired"`
	Battery     *int           `json:"battery,omitempty"`
	BackupOK    *time.Time     `json:"backup_ok,omitempty"`
	BackupError string         `json:"backup_error,omitempty"`
	ValuesAt    *time.Time     `json:"values_at,omitempty"`
	Components  []apiComponent `json:"components"`
	Actions     []string       `json:"actions"`
}

func toAPI(d *Device) apiDev {
	a := apiDev{MAC: d.MAC, Name: d.Name, Model: d.ModelName, Gen: d.Gen, IP: d.IP, Status: d.Status, LastSeen: d.LastSeen,
		Error: d.LastErr, Auth: d.AuthStatus, Firmware: d.FWVersion, Outdated: d.Outdated, FWLatest: d.FWLatest, Uptime: d.Uptime,
		RSSI: d.RSSI, Wired: d.Wired, Battery: d.Battery, Components: []apiComponent{}, Actions: []string{}}
	if b := d.Backup; b != nil {
		a.BackupError = b.Err
		if !b.OK.IsZero() {
			a.BackupOK = &b.OK
		}
	}
	ready := canRead(d)
	if ready {
		a.Actions = append(a.Actions, "reboot", "backup")
		if d.FWStable != "" && cmpVersion(d.FWStable, d.FWVersion) > 0 {
			a.Actions = append(a.Actions, "update")
		}
	}
	if d.Detail == nil {
		return a
	}
	a.ValuesAt = &d.Detail.At
	for _, c := range d.Detail.Components {
		ac := apiComponent{ID: c.Kind + ":" + strconv.Itoa(c.ID), Kind: c.Kind, Name: c.Name, On: c.On, State: c.State,
			Values: c.Values, Actions: []string{}}
		if ac.Values == nil {
			ac.Values = []Value{}
		}
		if ready && !d.Sleepy {
			ac.Actions = append(ac.Actions, componentActions(&c)...)
		}
		a.Components = append(a.Components, ac)
	}
	return a
}

func (w *Web) apiSummary(rw http.ResponseWriter, _ *http.Request) {
	n := map[string]int{"total": 0, "online": 0, "sleeping": 0, "offline": 0, "firmware_outdated": 0, "auth_problem": 0, "backup_error": 0}
	for _, d := range w.st.list() {
		n["total"]++
		n[d.Status]++
		if d.Outdated {
			n["firmware_outdated"]++
		}
		if d.AuthStatus == "missing" || d.AuthStatus == "failed" {
			n["auth_problem"]++
		}
		if d.Backup != nil && d.Backup.Err != "" {
			n["backup_error"]++
		}
	}
	writeJSON(rw, map[string]any{"name": "shelly-watcher", "version": version, "now": time.Now(),
		"uptime": int64(time.Since(startedAt).Seconds()), "actions_enabled": w.cfg.Get().APIActions, "counts": n})
}

func (w *Web) apiDevices(rw http.ResponseWriter, _ *http.Request) {
	out := []apiDev{}
	for _, l := range w.st.list() {
		if d, ok := w.st.get(l.MAC); ok {
			out = append(out, toAPI(&d))
		}
	}
	writeJSON(rw, map[string]any{"now": time.Now(), "devices": out})
}

func (w *Web) apiDevice(rw http.ResponseWriter, r *http.Request) {
	d, ok := w.st.get(r.PathValue("mac"))
	if !ok {
		http.NotFound(rw, r)
		return
	}
	writeJSON(rw, toAPI(&d))
}

// ---- Aktionen ----

type actionReq struct {
	Component string `json:"component"` // leer = ganzes Gerät
	Action    string `json:"action"`
	Value     *int   `json:"value"`   // Helligkeit bzw. Position in %
	Seconds   int    `json:"seconds"` // nur switch on/off: danach zurückschalten
}

// Gen2+-Namensraum der schaltbaren Lichtkomponenten.
var lightRPC = map[string]string{"light": "Light", "rgb": "RGB", "rgbw": "RGBW", "cct": "CCT", "rgbcct": "RGBCCT"}

func componentActions(c *Component) []string {
	switch {
	case c.Kind == "switch":
		return []string{"on", "off", "toggle"}
	case lightRPC[c.Kind] != "":
		return []string{"on", "off", "toggle", "brightness"}
	case c.Kind == "cover":
		a := []string{"open", "close", "stop"}
		if canPosition(c) {
			a = append(a, "position")
		}
		return a
	}
	return nil
}

// canPosition: Gen2+ meldet mit pos_control, ob der Rollladen kalibriert ist.
// Bei Gen1 zeigt sich das daran, dass eine Position gemeldet wird.
func canPosition(c *Component) bool {
	pos := false
	for _, v := range c.Values {
		switch v.Label {
		case "pos_control":
			b, _ := v.V.(bool)
			return b
		case "Position":
			f, _ := v.V.(float64)
			pos = f >= 0
		}
	}
	return pos
}

// actionPath baut den Gerätebefehl. c ist der gerade gelesene Stand.
func actionPath(gen int, model string, c *Component, a actionReq) (string, error) {
	on := a.Action == "on" || a.Action == "brightness"
	if a.Action == "toggle" {
		if c.On == nil {
			return "", errors.New("Schaltzustand unbekannt")
		}
		on = !*c.On
	}
	q := url.Values{}
	path := ""
	switch {
	case c.Kind == "cover" && gen >= 2:
		m := map[string]string{"open": "Open", "close": "Close", "stop": "Stop", "position": "GoToPosition"}[a.Action]
		path = "/rpc/Cover." + m
		if a.Action == "position" {
			q.Set("pos", strconv.Itoa(*a.Value))
		}
	case c.Kind == "cover":
		path = "/roller/" + strconv.Itoa(c.ID)
		q.Set("go", a.Action)
		if a.Action == "position" {
			q.Set("go", "to_pos")
			q.Set("roller_pos", strconv.Itoa(*a.Value))
		}
	case gen >= 2:
		ns := lightRPC[c.Kind]
		if c.Kind == "switch" {
			ns = "Switch"
		}
		path = "/rpc/" + ns + ".Set"
		q.Set("on", strconv.FormatBool(on))
		if a.Action == "brightness" {
			q.Set("brightness", strconv.Itoa(*a.Value))
		}
		if a.Seconds > 0 {
			q.Set("toggle_after", strconv.Itoa(a.Seconds))
		}
	default:
		mode := ""
		for _, v := range c.Values {
			if v.Label == "Modus" {
				mode, _ = v.V.(string)
			}
		}
		res := "light"
		switch {
		case c.Kind == "switch":
			res = "relay"
		case model == "SHRGBW2": // hat statt /light/ je Modus einen eigenen Pfad
			if mode != "color" && mode != "white" {
				return "", errors.New("Lichtmodus unbekannt")
			}
			res = mode
		}
		path = "/" + res + "/" + strconv.Itoa(c.ID)
		q.Set("turn", map[bool]string{true: "on", false: "off"}[on])
		if a.Action == "brightness" {
			k := "brightness"
			if mode == "color" {
				k = "gain" // im Farbmodus regelt gain die Helligkeit
			}
			q.Set(k, strconv.Itoa(*a.Value))
		}
		if a.Seconds > 0 {
			q.Set("timer", strconv.Itoa(a.Seconds))
		}
	}
	if gen >= 2 {
		q.Set("id", strconv.Itoa(c.ID))
	}
	return path + "?" + q.Encode(), nil
}

func (w *Web) apiAction(rw http.ResponseWriter, r *http.Request) {
	if !w.cfg.Get().APIActions {
		http.Error(rw, "Aktionen sind für die API nicht freigegeben (Einstellungen → API)", http.StatusForbidden)
		return
	}
	var a actionReq
	if json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&a) != nil {
		http.Error(rw, "ungültige Anfrage", http.StatusBadRequest)
		return
	}
	d, ok := w.st.get(r.PathValue("mac"))
	switch {
	case !ok:
		http.NotFound(rw, r)
		return
	case d.AuthEnable && !w.cfg.Get().webAuthEnabled():
		// Sonst könnte jeder im Netz sich in der offenen Oberfläche einen
		// Schlüssel erzeugen und damit geschützte Geräte schalten.
		http.Error(rw, "Dieses Shelly ist passwortgeschützt. Aktionen gehen erst, wenn auch die Weboberfläche ein Passwort hat.", http.StatusForbidden)
		return
	case !canRead(&d):
		http.Error(rw, "Gerät ist nicht online oder das Shelly-Passwort fehlt", http.StatusConflict)
		return
	}
	if a.Component == "" {
		switch a.Action {
		case "update":
			w.startUpdate(rw, r)
			return
		case "backup":
			w.backupNow(rw, r)
			return
		case "reboot":
		default:
			http.Error(rw, "unbekannte Aktion (ohne component: reboot, update, backup)", http.StatusBadRequest)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*w.cfg.Get().HTTPTimeout)
	defer cancel()
	// Aktueller Stand direkt vom Gerät: prüft die MAC und liefert den
	// Schaltzustand für toggle.
	obs, err := w.pr.probe(ctx, d.IP)
	switch {
	case err != nil:
		http.Error(rw, "Gerät antwortet nicht: "+err.Error(), http.StatusBadGateway)
		return
	case normMAC(obs.MAC) != d.MAC:
		http.Error(rw, errOtherDevice.Error(), http.StatusBadGateway)
		return
	case obs.AuthStatus != "ok" && obs.AuthStatus != "none":
		http.Error(rw, errAuth.Error(), http.StatusBadGateway)
		return
	}
	path := "/reboot"
	if obs.Gen >= 2 {
		path = "/rpc/Shelly.Reboot"
	}
	if a.Component != "" {
		var comp *Component
		if obs.Detail != nil {
			for i := range obs.Detail.Components {
				if c := &obs.Detail.Components[i]; c.Kind+":"+strconv.Itoa(c.ID) == a.Component {
					comp = c
				}
			}
		}
		if comp == nil {
			http.Error(rw, "unbekannte Komponente "+strconv.Quote(a.Component), http.StatusBadRequest)
			return
		}
		if msg := checkAction(comp, a); msg != "" {
			http.Error(rw, msg, http.StatusBadRequest)
			return
		}
		if path, err = actionPath(obs.Gen, obs.Model, comp, a); err != nil {
			http.Error(rw, err.Error(), http.StatusConflict)
			return
		}
	}
	mode := authBasic
	if obs.Gen >= 2 {
		mode = authDigest
	}
	log.Printf("API-Aktion %s (%s) von %s: %s %s", d.MAC, d.Name, r.RemoteAddr, a.Component, a.Action)
	var resp json.RawMessage
	if err := w.pr.get(ctx, d.IP, path, mode, &resp); err != nil {
		http.Error(rw, "Gerät hat die Aktion nicht bestätigt: "+err.Error(), http.StatusBadGateway)
		return
	}
	// Neuen Zustand zurückgeben. Klappt das Nachlesen nicht (Neustart), bleibt
	// der letzte Stand stehen, die Aktion selbst war erfolgreich.
	if a.Action != "reboot" {
		time.Sleep(300 * time.Millisecond)
		if nu, err := w.pr.probe(ctx, d.IP); err == nil && normMAC(nu.MAC) == d.MAC {
			w.st.apply(nu, "poll")
		}
	}
	d, _ = w.st.get(d.MAC)
	writeJSON(rw, map[string]any{"ok": true, "device": toAPI(&d)})
}

// checkAction prüft Aktion und Werte; leer = in Ordnung.
func checkAction(c *Component, a actionReq) string {
	allowed := componentActions(c)
	if !slices.Contains(allowed, a.Action) {
		if len(allowed) == 0 {
			return "Diese Komponente lässt sich nicht schalten"
		}
		return fmt.Sprintf("Aktion %q nicht möglich, erlaubt: %s", a.Action, strings.Join(allowed, ", "))
	}
	if a.Action == "brightness" || a.Action == "position" {
		lo := 0
		if a.Action == "brightness" {
			lo = 1 // 0 wäre "aus", dafür gibt es off
		}
		if a.Value == nil || *a.Value < lo || *a.Value > 100 {
			return fmt.Sprintf("value: %d bis 100 erwartet", lo)
		}
	}
	if a.Seconds != 0 && (c.Kind != "switch" || a.Seconds < 0 || a.Seconds > 86400) {
		return "seconds: nur bei Schaltern, 1 bis 86400"
	}
	return ""
}
