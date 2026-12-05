package control

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/VoltTech21/reostream/internal/config"
	"github.com/VoltTech21/reostream/internal/homekit"
)

type fakeHomeKit struct {
	mu        sync.Mutex
	applied   []*config.Config
	resets    int
	resetCams []string
	status    homekit.Status
	unbelled  []string
}

func (f *fakeHomeKit) ForgetDoorbell(camera string) {
	f.mu.Lock()
	f.unbelled = append(f.unbelled, camera)
	f.mu.Unlock()
}

func (f *fakeHomeKit) Apply(cfg *config.Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, cfg)
	f.status.On = cfg.HomeKit != nil
	return nil
}
func (f *fakeHomeKit) Status() homekit.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}
func (f *fakeHomeKit) Reset() error { f.mu.Lock(); f.resets++; f.mu.Unlock(); return nil }
func (f *fakeHomeKit) ResetStandalone(camera string) error {
	f.mu.Lock()
	f.resetCams = append(f.resetCams, camera)
	f.mu.Unlock()
	return nil
}
func (f *fakeHomeKit) Alert(camera, kind string, on bool) {}

func postHomeKit(s *Server, path, form string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	switch {
	case strings.HasSuffix(path, "/reset"):
		s.serveHomeKitReset(w, req)
	case strings.HasSuffix(path, "/cameras"):
		s.saveHomeKitCameras(w, req)
	default:
		s.saveHomeKitPage(w, req)
	}
	return w
}

// The page turns HomeKit on and off in the config, keeps a code set by
// hand, and the bridge and the alert relay follow; the camera alerts reach
// the bridge only while it is on.
func TestTheHomeKitPageTurnsItOnAndOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	base := "listen = \"0.0.0.0:8560\"\n\n[control]\nlisten = \"0.0.0.0:8562\"\nallow_no_password = true\n"
	os.WriteFile(path, []byte(base+"\n[homekit]\npin = \"135-79-246\"\n"), 0o600)
	s := newTestServer(t, noCamera(Options{ConfigPath: path, AllowNoPassword: true}))
	hk := &fakeHomeKit{}
	s.SetHomeKit(hk)
	t.Cleanup(func() {
		s.SetAlertListener(nil)
		s.syncRelay()
	})
	s.relay.mu.Lock()
	listening := s.relay.listen != nil
	s.relay.mu.Unlock()
	if !listening || !hk.Status().On {
		t.Fatal("HomeKit on in the file, but the bridge or its alerts are off")
	}

	postHomeKit(s, "/settings/homekit", "on=1&name=Shop&port=51900")
	cfg, err := config.LoadRaw(path)
	if err != nil || cfg.HomeKit == nil || cfg.HomeKit.Name != "Shop" || cfg.HomeKit.Port != 51900 || cfg.HomeKit.Pin != "135-79-246" {
		t.Fatalf("after save: %+v %v", cfg.HomeKit, err)
	}

	w := httptest.NewRecorder()
	hk.mu.Lock()
	hk.status = homekit.Status{On: true, Name: "Shop", Code: "135-79-246", SetupURI: "X-HM://0081YCYEPAB12"}
	hk.mu.Unlock()
	s.serveHomeKitPage(w, httptest.NewRequest(http.MethodGet, "/settings/homekit", nil))
	body := w.Body.String()
	if !strings.Contains(body, "135-79-246") || !strings.Contains(body, `class="hk-qr"`) {
		t.Fatalf("the unpaired page shows no code or QR code:\n%s", body)
	}

	if postHomeKit(s, "/settings/homekit/reset", ""); hk.resets != 0 {
		t.Fatal("reset without the box ticked")
	}
	if postHomeKit(s, "/settings/homekit/reset", "sure=1"); hk.resets != 1 {
		t.Fatal("reset with the box ticked did nothing")
	}

	postHomeKit(s, "/settings/homekit", "")
	if cfg, _ := config.LoadRaw(path); cfg.HomeKit != nil {
		t.Fatal("turned off, but [homekit] is still in the file")
	}
	s.relay.mu.Lock()
	listening = s.relay.listen != nil
	s.relay.mu.Unlock()
	if listening || hk.Status().On {
		t.Fatal("turned off, but the bridge or its alerts are still on")
	}
	if strings.Contains(mustRead(t, path), "[homekit]") {
		t.Fatal("an empty [homekit] header was left behind")
	}
}

func mustRead(t *testing.T, path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The live view list sets homekit_main per camera: ticked on, unticked
// off, and a camera the form did not show is left as it is.
func TestTheHomeKitPageSetsMainStreamPerCamera(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cams := ""
	for i, n := range []string{"door", "yard", "shed"} {
		cams += "\n[[camera]]\nname = \"" + n + "\"\naddress = \"192.0.2." + string(rune('1'+i)) + "\"\nusername = \"admin\"\nstreams = [\"main\", \"sub\"]\n"
	}
	cams += "homekit_main = true\n" // shed
	os.WriteFile(path, []byte("listen = \"0.0.0.0:8560\"\n\n[control]\nlisten = \"0.0.0.0:8562\"\nallow_no_password = true\n\n[homekit]\n"+cams), 0o600)
	s := newTestServer(t, noCamera(Options{ConfigPath: path, AllowNoPassword: true}))
	hk := &fakeHomeKit{}
	s.SetHomeKit(hk)
	t.Cleanup(func() {
		s.SetAlertListener(nil)
		s.syncRelay()
	})

	w := httptest.NewRecorder()
	s.serveHomeKitPage(w, httptest.NewRequest(http.MethodGet, "/settings/homekit", nil))
	if body := w.Body.String(); !strings.Contains(body, `<option value="main" selected>`) || strings.Count(body, `<option value="main" selected>`) != 1 {
		t.Fatalf("the list does not show homekit_main:\n%s", body)
	}

	postHomeKit(s, "/settings/homekit/cameras", "cam=door&cam=yard&live.door=main&live.yard=sub")
	cfg, err := config.LoadRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, c := range cfg.Cameras {
		got[c.Name] = c.HomeKitMain
	}
	if !got["door"] || got["yard"] || !got["shed"] {
		t.Fatalf("after save: %v", got)
	}
	postHomeKit(s, "/settings/homekit/cameras", "cam=door&cam=shed&live.door=sub&live.shed=sub")
	cfg, _ = config.LoadRaw(path)
	for _, c := range cfg.Cameras {
		if c.HomeKitMain {
			t.Fatalf("%s still has homekit_main after unticking", c.Name)
		}
	}
}

// The HKSV and standalone boxes edit [homekit] hksv and standalone: "*"
// is spelt out so one camera can be unticked, and saving the main HomeKit
// form afterwards keeps both lists.
func TestTheHomeKitPageSetsRecordingAndStandalone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cams := ""
	for i, n := range []string{"door", "yard"} {
		cams += "\n[[camera]]\nname = \"" + n + "\"\naddress = \"192.0.2." + string(rune('1'+i)) + "\"\nusername = \"admin\"\nstreams = [\"main\", \"sub\"]\n"
	}
	os.WriteFile(path, []byte("listen = \"0.0.0.0:8560\"\n\n[control]\nlisten = \"0.0.0.0:8562\"\nallow_no_password = true\n\n[homekit]\nhksv = [\"*\"]\n"+cams), 0o600)
	s := newTestServer(t, noCamera(Options{ConfigPath: path, AllowNoPassword: true}))
	fake := &fakeHomeKit{}
	s.SetHomeKit(fake)
	t.Cleanup(func() {
		s.SetAlertListener(nil)
		s.syncRelay()
	})

	postHomeKit(s, "/settings/homekit/cameras", "cam=door&cam=yard&hksv.door=legacy&hksv.yard=v3&mode.door=bridge&mode.yard=standalone")
	cfg, err := config.LoadRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.HomeKit.HKSV, []string{"door"}) || !slices.Equal(cfg.HomeKit.HKSV3, []string{"yard"}) || !slices.Equal(cfg.HomeKit.Standalone, []string{"yard"}) {
		t.Fatalf("after save: hksv %v, hksv3 %v, standalone %v", cfg.HomeKit.HKSV, cfg.HomeKit.HKSV3, cfg.HomeKit.Standalone)
	}
	// A page loaded before that save shows the old values: saving it
	// unchanged keeps the new ones, and only the row edited on it moves.
	postHomeKit(s, "/settings/homekit/cameras", "cam=door&cam=yard&hksv.door=legacy&was.hksv.door=legacy&hksv.yard=off&was.hksv.yard=legacy&mode.door=bridge&was.mode.door=bridge&mode.yard=bridge&was.mode.yard=bridge")
	cfg, _ = config.LoadRaw(path)
	if !slices.Equal(cfg.HomeKit.HKSV, []string{"door"}) || len(cfg.HomeKit.HKSV3) != 0 || !slices.Equal(cfg.HomeKit.Standalone, []string{"yard"}) {
		t.Fatalf("a stale page: hksv %v, hksv3 %v, standalone %v", cfg.HomeKit.HKSV, cfg.HomeKit.HKSV3, cfg.HomeKit.Standalone)
	}
	postHomeKit(s, "/settings/homekit/cameras", "cam=yard&hksv.yard=v3&was.hksv.yard=off")
	postHomeKit(s, "/settings/homekit/cameras", "cam=door&cam=yard&talk.door=off&was.talk.door=auto&talk.yard=auto&was.talk.yard=auto&doorbell.door=yes&doorbell.door=no&was.doorbell.door=no&doorbell.yard=no&was.doorbell.yard=no")
	cfg, _ = config.LoadRaw(path)
	if !slices.Equal(cfg.HomeKit.NoTalk, []string{"door"}) || len(cfg.HomeKit.Talk) != 0 || !slices.Equal(cfg.HomeKit.Doorbell, []string{"door"}) {
		t.Fatalf("talk %v, no_talk %v, doorbell %v", cfg.HomeKit.Talk, cfg.HomeKit.NoTalk, cfg.HomeKit.Doorbell)
	}
	postHomeKit(s, "/settings/homekit/cameras", "cam=door&talk.door=auto&was.talk.door=off")
	cfg, _ = config.LoadRaw(path)
	if len(cfg.HomeKit.NoTalk) != 0 || !slices.Equal(cfg.HomeKit.Doorbell, []string{"door"}) {
		t.Fatalf("back to the camera's answer: no_talk %v, doorbell %v", cfg.HomeKit.NoTalk, cfg.HomeKit.Doorbell)
	}
	// Unticked: off the list, and a doorbell learned from a press is
	// forgotten too.
	postHomeKit(s, "/settings/homekit/cameras", "cam=door&cam=yard&doorbell.door=no&was.doorbell.door=yes&doorbell.yard=no&was.doorbell.yard=no")
	cfg, _ = config.LoadRaw(path)
	if len(cfg.HomeKit.Doorbell) != 0 || !slices.Equal(fake.unbelled, []string{"door"}) {
		t.Fatalf("unticked: doorbell %v, forgotten %v", cfg.HomeKit.Doorbell, fake.unbelled)
	}
	postHomeKit(s, "/settings/homekit", "on=1&name=Shop&port=51900")
	cfg, _ = config.LoadRaw(path)
	if !slices.Equal(cfg.HomeKit.HKSV, []string{"door"}) || !slices.Equal(cfg.HomeKit.Standalone, []string{"yard"}) {
		t.Fatalf("the main form lost the lists: hksv %v, standalone %v", cfg.HomeKit.HKSV, cfg.HomeKit.Standalone)
	}
}

// A standalone camera's reset needs the box ticked, and names the camera.
func TestTheHomeKitPageResetsAStandaloneCamera(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("listen = \"0.0.0.0:8560\"\n\n[control]\nlisten = \"0.0.0.0:8562\"\nallow_no_password = true\n\n[homekit]\n"), 0o600)
	s := newTestServer(t, noCamera(Options{ConfigPath: path, AllowNoPassword: true}))
	hk := &fakeHomeKit{}
	s.SetHomeKit(hk)
	t.Cleanup(func() {
		s.SetAlertListener(nil)
		s.syncRelay()
	})
	req := func(form string) {
		r := httptest.NewRequest(http.MethodPost, "/settings/homekit/reset-camera", strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		s.serveHomeKitResetCamera(httptest.NewRecorder(), r)
	}
	req("camera=door")
	req("camera=door&sure=1")
	if !slices.Equal(hk.resetCams, []string{"door"}) {
		t.Fatalf("reset %v", hk.resetCams)
	}
}
