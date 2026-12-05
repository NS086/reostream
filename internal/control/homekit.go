package control

import (
	"fmt"
	"html/template"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"rsc.io/qr"

	"github.com/VoltTech21/reostream/internal/alarms"
	"github.com/VoltTech21/reostream/internal/config"
	"github.com/VoltTech21/reostream/internal/homekit"
)

// HomeKit is the bridge as the page sees it: homekit.Manager.
type HomeKit interface {
	Apply(cfg *config.Config) error
	Status() homekit.Status
	Reset() error
	ResetStandalone(camera string) error
	ForgetDoorbell(camera string)
	Alert(camera, kind string, on bool)
}

// SetHomeKit gives the page the HomeKit bridge and applies the config to
// it. Its motion sensors hear the cameras' alerts while it is on.
func (s *Server) SetHomeKit(hk HomeKit) {
	s.hkMu.Lock()
	s.hk = hk
	s.hkMu.Unlock()
	s.syncHomeKit()
}

func (s *Server) homeKit() HomeKit {
	s.hkMu.Lock()
	defer s.hkMu.Unlock()
	return s.hk
}

// syncHomeKit makes the bridge follow the config file, as syncRelay does
// for the alert relay.
func (s *Server) syncHomeKit() {
	hk := s.homeKit()
	if hk == nil {
		return
	}
	cfg, err := config.Load(s.opts.ConfigPath)
	if err != nil {
		return
	}
	if err := hk.Apply(cfg); err != nil {
		log.Printf("homekit: %v", err)
	}
	// The relay runs the cameras' alert connections; with HomeKit off and
	// nothing else to send to, it should not.
	if cfg.HomeKit != nil {
		s.SetAlertListener(func(c alarms.Change) { hk.Alert(c.Camera, c.Kind, c.On) })
	} else {
		s.SetAlertListener(nil)
	}
}

type homeKitPage struct {
	Title      string
	Flash      *Flash
	Status     homekit.Status
	Name       string
	Port       int
	Config     bool // the config has a [homekit] section
	QR         template.HTML
	Default    int
	Cameras    []homeKitCamera
	Standalone []homeKitStandalone
}

// homeKitCamera is one camera's row in the live view list.
type homeKitCamera struct {
	Name    string
	HasMain bool // runs a main stream, so there is a choice
	HasSub  bool
	Main    bool // homekit_main
	// HKSV is "off", "legacy" or "v3", from [homekit] hksv and hksv3.
	HKSV string
	// Standalone is the camera's entry in [homekit] standalone.
	Standalone bool
	// Talk is "auto" (the camera's own answer), "on" or "off", from
	// [homekit] talk and no_talk; Doorbell that it is one, from [homekit]
	// doorbell or learned from a press.
	Talk     string
	Doorbell bool
	// Pairing is a standalone camera's pairing, once it runs.
	Pairing *homeKitStandalone
}

// homeKitStandalone is a standalone camera's pairing box.
type homeKitStandalone struct {
	homekit.StandaloneStatus
	QR template.HTML
}

// inList reports whether a [homekit] camera list names camera, or is "*".
func inList(list []string, camera string) bool {
	return slices.Contains(list, camera) || slices.Contains(list, "*")
}

// talkMode is camera's talk button setting: "on" or "off" when the page set
// it, "auto" to go by the camera.
func talkMode(hk config.HomeKitConfig, camera string) string {
	switch {
	case inList(hk.NoTalk, camera):
		return "off"
	case inList(hk.Talk, camera):
		return "on"
	}
	return "auto"
}

// hksvMode is camera's HomeKit Secure Video mode: HKSV3 wins over legacy.
func hksvMode(hk config.HomeKitConfig, camera string) string {
	switch {
	case inList(hk.HKSV3, camera):
		return "v3"
	case inList(hk.HKSV, camera):
		return "legacy"
	}
	return "off"
}

// homeKitSection writes the [homekit] section for hk.
func homeKitSection(hk config.HomeKitConfig) string {
	var b strings.Builder
	b.WriteString("[homekit]\n")
	if hk.Name != "" {
		fmt.Fprintf(&b, "name = %q\n", hk.Name)
	}
	if hk.Port != 0 {
		fmt.Fprintf(&b, "port = %d\n", hk.Port)
	}
	if hk.Pin != "" {
		fmt.Fprintf(&b, "pin = %q\n", hk.Pin)
	}
	for _, l := range []struct {
		key  string
		list []string
	}{{"hksv", hk.HKSV}, {"hksv3", hk.HKSV3}, {"standalone", hk.Standalone}, {"doorbell", hk.Doorbell}, {"talk", hk.Talk}, {"no_talk", hk.NoTalk}} {
		if len(l.list) == 0 {
			continue
		}
		q := make([]string, len(l.list))
		for i, v := range l.list {
			q[i] = strconv.Quote(v)
		}
		fmt.Fprintf(&b, "%s = [%s]\n", l.key, strings.Join(q, ", "))
	}
	return b.String()
}

func (s *Server) serveHomeKitPage(w http.ResponseWriter, r *http.Request) {
	page := homeKitPage{Title: "HomeKit", Flash: s.takeFlash(r), Default: homekit.DefaultPort}
	if cfg, err := config.LoadRaw(s.opts.ConfigPath); err == nil && cfg.HomeKit != nil {
		page.Config = true
		page.Name, page.Port = cfg.HomeKit.Name, cfg.HomeKit.Port
		for _, c := range cfg.Cameras {
			if c.Sleeps() {
				continue
			}
			page.Cameras = append(page.Cameras, homeKitCamera{
				Name: c.Name, Main: c.HomeKitMain,
				HasMain: slices.Contains(c.Streams, "main"), HasSub: slices.Contains(c.Streams, "sub"),
				HKSV: hksvMode(*cfg.HomeKit, c.Name), Standalone: inList(cfg.HomeKit.Standalone, c.Name),
				Talk: talkMode(*cfg.HomeKit, c.Name), Doorbell: inList(cfg.HomeKit.Doorbell, c.Name),
			})
		}
	}
	if hk := s.homeKit(); hk != nil {
		page.Status = hk.Status()
		if page.Status.On && !page.Status.Paired {
			page.QR = qrSVG(page.Status.SetupURI)
		}
		for _, sa := range page.Status.Standalone {
			box := homeKitStandalone{StandaloneStatus: sa}
			if !sa.Paired {
				box.QR = qrSVG(sa.SetupURI)
			}
			page.Standalone = append(page.Standalone, box)
		}
		for i := range page.Cameras {
			if slices.Contains(page.Status.Doorbells, page.Cameras[i].Name) {
				page.Cameras[i].Doorbell = true
			}
			for j := range page.Standalone {
				if page.Standalone[j].Name == page.Cameras[i].Name {
					page.Cameras[i].Pairing = &page.Standalone[j]
				}
			}
		}
	}
	s.render(w, r, "homekit.html", page)
}

func (s *Server) saveHomeKitPage(w http.ResponseWriter, r *http.Request) {
	on := r.FormValue("on") == "1"
	name := strings.TrimSpace(r.FormValue("name"))
	port := 0
	if p := strings.TrimSpace(r.FormValue("port")); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not saved: the port is a number from 1 to 65535"})
			http.Redirect(w, r, "/settings/homekit", http.StatusSeeOther)
			return
		}
		port = n
	}
	text, err := loadRawConfig(s.opts.ConfigPath)
	if err == nil {
		var section string
		if on {
			// The code, and the camera lists set below on this page, are
			// kept: this form has no boxes for them.
			hk := config.HomeKitConfig{}
			if cfg, err := config.LoadRaw(s.opts.ConfigPath); err == nil && cfg.HomeKit != nil {
				hk = *cfg.HomeKit
			}
			hk.Name, hk.Port = name, port
			section = homeKitSection(hk)
		}
		if on || hasSection(text, "homekit") {
			_, err = s.writeAndApply(upsertSection(text, "homekit", section))
		}
	}
	if err != nil {
		s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not saved: " + err.Error()})
	} else {
		s.syncHomeKit()
		s.setFlash(w, r, Flash{Outcome: "confirmed", Message: "Saved"})
	}
	http.Redirect(w, r, "/settings/homekit", http.StatusSeeOther)
}

// saveHomeKitCameras saves the camera table: each row's live view stream
// (homekit_main), how it is published (the standalone list) and its
// HomeKit Secure Video mode (the hksv and hksv3 lists). The form names
// every camera it showed in "cam"; a camera added since the page loaded is
// left as it is. Each select carries the value the page showed beside it
// ("was."), and only a value changed on the page is saved: a page loaded
// before config.toml changed must not put the old values back.
func (s *Server) saveHomeKitCameras(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	shown := r.Form["cam"]
	// edited is the value the form sets field.camera to, if it was changed
	// on the page.
	edited := func(field, camera string) (string, bool) {
		v := r.FormValue(field + "." + camera)
		was, ok := r.Form["was."+field+"."+camera]
		return v, v != "" && slices.Contains(shown, camera) && (!ok || was[0] != v)
	}
	text, err := loadRawConfig(s.opts.ConfigPath)
	var cfg *config.Config
	if err == nil {
		cfg, err = config.LoadRaw(s.opts.ConfigPath)
	}
	changed := false
	var unbell []string
	if err == nil {
		for _, cam := range cfg.Cameras {
			live, ok := edited("live", cam.Name)
			if !ok {
				continue
			}
			want := live == "main"
			if cam.HomeKitMain == want {
				continue
			}
			cam.HomeKitMain = want
			if text, err = upsertCameraBlock(text, cam); err != nil {
				break
			}
			changed = true
		}
	}
	if err == nil && cfg.HomeKit != nil && len(shown) > 0 {
		hk := *cfg.HomeKit
		var all []string
		for _, c := range cfg.Cameras {
			if !c.Sleeps() {
				all = append(all, c.Name)
			}
		}
		set := func(list *[]string, field, value string) {
			on := func(n string) (bool, bool) {
				v, ok := edited(field, n)
				return v == value, ok
			}
			// "*" written by hand stands for every camera: spell it out so
			// one camera can be taken off it.
			var out []string
			if slices.Contains(*list, "*") {
				out = append(out, all...)
			} else {
				out = append(out, *list...)
			}
			out = slices.DeleteFunc(out, func(n string) bool { in, ok := on(n); return ok && !in })
			for _, n := range shown {
				if in, ok := on(n); ok && in && !slices.Contains(out, n) {
					out = append(out, n)
				}
			}
			slices.Sort(out)
			if !slices.Equal(out, *list) {
				*list = out
				changed = true
			}
		}
		set(&hk.Standalone, "mode", "standalone")
		set(&hk.HKSV, "hksv", "legacy")
		set(&hk.HKSV3, "hksv", "v3")
		set(&hk.Talk, "talk", "on")
		set(&hk.NoTalk, "talk", "off")
		set(&hk.Doorbell, "doorbell", "yes")
		// Unticking a doorbell learned from a press forgets that too.
		for _, n := range shown {
			if v, ok := edited("doorbell", n); ok && v != "yes" {
				unbell = append(unbell, n)
			}
		}
		text = upsertSection(text, "homekit", homeKitSection(hk))
	}
	if err == nil && changed {
		_, err = s.writeAndApply(text)
	}
	if hk := s.homeKit(); err == nil && hk != nil {
		for _, n := range unbell {
			hk.ForgetDoorbell(n)
		}
	}
	if err != nil {
		s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not saved: " + err.Error()})
	} else {
		s.syncHomeKit()
		s.setFlash(w, r, Flash{Outcome: "confirmed", Message: "Saved. A camera moved between the bridge and standalone, or given another Secure Video mode, has to be removed from the Home app and added again; a live view change shows the next time the camera is opened."})
	}
	http.Redirect(w, r, "/settings/homekit", http.StatusSeeOther)
}

func (s *Server) serveHomeKitReset(w http.ResponseWriter, r *http.Request) {
	hk := s.homeKit()
	switch {
	case r.FormValue("sure") != "1":
		s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not reset: tick the box to confirm"})
	case hk == nil:
		s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not reset: HomeKit is not running"})
	default:
		if err := hk.Reset(); err != nil {
			s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not reset: " + err.Error()})
		} else {
			s.setFlash(w, r, Flash{Outcome: "confirmed", Message: "Reset. Remove the old bridge from the Home app, then add it again with the code below."})
		}
	}
	http.Redirect(w, r, "/settings/homekit", http.StatusSeeOther)
}

// serveHomeKitResetCamera forgets one standalone camera's pairing.
func (s *Server) serveHomeKitResetCamera(w http.ResponseWriter, r *http.Request) {
	hk := s.homeKit()
	camera := r.FormValue("camera")
	switch {
	case r.FormValue("sure") != "1":
		s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not reset: tick the box to confirm"})
	case hk == nil:
		s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not reset: HomeKit is not running"})
	default:
		if err := hk.ResetStandalone(camera); err != nil {
			s.setFlash(w, r, Flash{Outcome: "refused", Message: "Not reset: " + err.Error()})
		} else {
			s.setFlash(w, r, Flash{Outcome: "confirmed", Message: "Reset " + camera + ". Remove it from the Home app if it is still there, then add it again with its QR code below."})
		}
	}
	http.Redirect(w, r, "/settings/homekit", http.StatusSeeOther)
}

func hasSection(text, name string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == "["+name+"]" {
			return true
		}
	}
	return false
}

// qrSVG draws text as a QR code, dark squares on the page's own background.
func qrSVG(text string) template.HTML {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		return ""
	}
	const quiet = 4
	n := code.Size + 2*quiet
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="hk-qr" viewBox="0 0 %d %d" role="img" aria-label="HomeKit setup code" shape-rendering="crispEdges"><rect width="%d" height="%d" fill="#fff"/><path fill="#000" d="`, n, n, n, n)
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; x++ {
			if code.Black(x, y) {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+quiet, y+quiet)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String())
}
