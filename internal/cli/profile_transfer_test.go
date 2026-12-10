package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// transferAPI serves GET /me/profile/export and POST /me/profile/import. Every import body
// is recorded, and each call reports the places and achievements it was sent as created.
type transferAPI struct {
	mu       sync.Mutex
	sections []string
	imports  []map[string]json.RawMessage
	// failCall, when set, makes that import call (1-based) answer 500.
	failCall int
}

func newTransferAPI(t *testing.T) (*httptest.Server, *transferAPI) {
	t.Helper()
	rec := &transferAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/me/profile/export":
			rec.sections = append(rec.sections, r.URL.Query().Get("sections"))
			w.Write([]byte(`{"data":{"format":"freehire.profile","version":1,"profile":{"skills":["go"]},"experience":{"employments":[],"unplaced":[]}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/me/profile/import":
			b, _ := io.ReadAll(r.Body)
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(b, &doc); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rec.imports = append(rec.imports, doc)
			if len(rec.imports) == rec.failCall {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			var imported []string
			for _, s := range profileSections {
				if _, ok := doc[s]; ok {
					imported = append(imported, s)
				}
			}
			places, atoms := countSent(doc["experience"])
			out, _ := json.Marshal(map[string]any{"imported": imported, "experience": map[string]int{
				"employments_created": places, "achievements_created": atoms,
			}})
			fmt.Fprintf(w, `{"data":%s}`, out)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func countSent(raw json.RawMessage) (places, atoms int) {
	var exp struct {
		Employments []struct {
			Achievements []json.RawMessage `json:"achievements"`
		} `json:"employments"`
		Unplaced []json.RawMessage `json:"unplaced"`
	}
	_ = json.Unmarshal(raw, &exp)
	for _, e := range exp.Employments {
		atoms += len(e.Achievements)
	}
	return len(exp.Employments), atoms + len(exp.Unplaced)
}

func TestProfileExportWritesTheDocumentToAFile(t *testing.T) {
	srv, rec := newTransferAPI(t)
	t.Setenv("FREEHIRE_TOKEN", "good")
	path := filepath.Join(t.TempDir(), "profile.json")

	out, err := run(t, "--api-url", srv.URL, "profile", "export", "--sections", "profile,experience", "-o", path)
	if err != nil {
		t.Fatalf("export: %v (%s)", err, out)
	}
	if got := rec.sections; len(got) != 1 || got[0] != "profile,experience" {
		t.Errorf("sections sent = %q, want profile,experience", got)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), "{\n  \"format\": \"freehire.profile\"") {
		t.Errorf("the file should hold the bare document, indented, keys in order:\n%s", b)
	}
}

func TestProfileExportRefusesAnUnknownSection(t *testing.T) {
	srv, rec := newTransferAPI(t)
	t.Setenv("FREEHIRE_TOKEN", "good")

	if _, err := run(t, "--api-url", srv.URL, "profile", "export", "--sections", "contacts"); err == nil {
		t.Fatal("an unknown section should be refused")
	}
	if len(rec.sections) != 0 {
		t.Error("nothing should reach the server")
	}
}

func TestProfileImportKeepsOnlyTheNamedSections(t *testing.T) {
	srv, rec := newTransferAPI(t)
	t.Setenv("FREEHIRE_TOKEN", "good")
	path := filepath.Join(t.TempDir(), "profile.json")
	doc := `{"format":"freehire.profile","version":1,"profile":{"skills":["go"]},"about":{"headline":"x"},` +
		`"experience":{"employments":[{"kind":"job","company":"Acme","role":"Dev","achievements":[{"claim":"a"}]}],"unplaced":[]}}`
	os.WriteFile(path, []byte(doc), 0o600)

	out, err := run(t, "--api-url", srv.URL, "profile", "import", "--sections", "experience", path)
	if err != nil {
		t.Fatalf("import: %v (%s)", err, out)
	}
	if len(rec.imports) != 1 {
		t.Fatalf("calls = %d, want 1", len(rec.imports))
	}
	sent := rec.imports[0]
	if _, ok := sent["profile"]; ok {
		t.Error("profile was not asked for and should not be sent")
	}
	if _, ok := sent["about"]; ok {
		t.Error("about was not asked for and should not be sent")
	}
	if string(sent["format"]) != `"freehire.profile"` {
		t.Errorf("the header should travel with the sections, got %s", sent["format"])
	}
	for _, want := range []string{"experience", "1 added"} {
		if !strings.Contains(out, want) {
			t.Errorf("report is missing %q:\n%s", want, out)
		}
	}
}

// A bank past the server's per-call limit goes in several calls; the first one carries the
// other sections, the rest only experience, and the report sums them.
func TestProfileImportSplitsABigBank(t *testing.T) {
	srv, rec := newTransferAPI(t)
	t.Setenv("FREEHIRE_TOKEN", "good")

	places := make([]string, importMaxPlaces+5)
	for i := range places {
		places[i] = fmt.Sprintf(`{"kind":"job","company":"C%d","role":"Dev","achievements":[{"claim":"a"},{"claim":"b"}]}`, i)
	}
	doc := `{"data":{"version":1,"profile":{"skills":["go"]},"experience":{"employments":[` +
		strings.Join(places, ",") + `],"unplaced":[{"claim":"loose"}]}}}`
	path := filepath.Join(t.TempDir(), "big.json")
	os.WriteFile(path, []byte(doc), 0o600)

	out, err := run(t, "--json", "--api-url", srv.URL, "profile", "import", path)
	if err != nil {
		t.Fatalf("import: %v (%s)", err, out)
	}
	if len(rec.imports) != 2 {
		t.Fatalf("calls = %d, want 2", len(rec.imports))
	}
	if _, ok := rec.imports[0]["profile"]; !ok {
		t.Error("the first call should carry the profile section")
	}
	if _, ok := rec.imports[1]["profile"]; ok {
		t.Error("later calls should carry experience only")
	}
	if _, ok := rec.imports[0]["data"]; ok {
		t.Error("the envelope should be gone from the request")
	}
	if string(rec.imports[1]["version"]) != "1" {
		t.Error("later calls should keep the version header")
	}
	var report importReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("--json output is not the report: %v\n%s", err, out)
	}
	if e := report.Experience; e == nil || e.EmploymentsCreated != len(places) || e.AchievementsCreated != 2*len(places)+1 {
		t.Errorf("summed counters = %+v, want %d places and %d achievements", e, len(places), 2*len(places)+1)
	}
	if report.Calls != 2 {
		t.Errorf("calls = %d, want 2", report.Calls)
	}
}

func TestProfileImportRefusesADocumentWithNothingToLoad(t *testing.T) {
	srv, rec := newTransferAPI(t)
	t.Setenv("FREEHIRE_TOKEN", "good")
	path := filepath.Join(t.TempDir(), "p.json")
	os.WriteFile(path, []byte(`{"format":"freehire.profile","version":1,"profile":{}}`), 0o600)

	if _, err := run(t, "--api-url", srv.URL, "profile", "import", "--sections", "about", path); err == nil {
		t.Fatal("a filter that leaves nothing should be refused")
	}
	if len(rec.imports) != 0 {
		t.Error("nothing should reach the server")
	}
}

// One place with more achievements than a call takes goes out as copies of the place, each
// with a share; the server matches them to one place.
func TestProfileImportSplitsAnOversizedPlace(t *testing.T) {
	srv, rec := newTransferAPI(t)
	t.Setenv("FREEHIRE_TOKEN", "good")

	atoms := make([]string, importMaxAchievements+1)
	for i := range atoms {
		atoms[i] = fmt.Sprintf(`{"claim":"a%d"}`, i)
	}
	doc := `{"version":1,"experience":{"employments":[{"kind":"job","company":"Acme","role":"Dev","achievements":[` +
		strings.Join(atoms, ",") + `]}]}}`
	path := filepath.Join(t.TempDir(), "big.json")
	os.WriteFile(path, []byte(doc), 0o600)

	if out, err := run(t, "--api-url", srv.URL, "profile", "import", path); err != nil {
		t.Fatalf("import: %v (%s)", err, out)
	}
	if len(rec.imports) != 2 {
		t.Fatalf("calls = %d, want 2", len(rec.imports))
	}
	for i, want := range []int{importMaxAchievements, 1} {
		var exp struct {
			Employments []struct {
				Company      string            `json:"company"`
				Achievements []json.RawMessage `json:"achievements"`
			} `json:"employments"`
		}
		json.Unmarshal(rec.imports[i]["experience"], &exp)
		if len(exp.Employments) != 1 || exp.Employments[0].Company != "Acme" || len(exp.Employments[0].Achievements) != want {
			t.Errorf("call %d: %+v, want Acme with %d achievements", i+1, len(exp.Employments), want)
		}
	}
}

func TestProfileExportNarrowsAnExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no owner-only file mode")
	}
	srv, _ := newTransferAPI(t)
	t.Setenv("FREEHIRE_TOKEN", "good")
	path := filepath.Join(t.TempDir(), "profile.json")
	os.WriteFile(path, []byte(strings.Repeat("x", 10000)), 0o644)

	if out, err := run(t, "--api-url", srv.URL, "profile", "export", "-o", path); err != nil {
		t.Fatalf("export: %v (%s)", err, out)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
	if b, _ := os.ReadFile(path); !json.Valid(b) {
		t.Error("the old contents should be gone")
	}
}

func TestProfileImportShowsWhatLandedBeforeALaterCallFails(t *testing.T) {
	srv, rec := newTransferAPI(t)
	rec.failCall = 2
	t.Setenv("FREEHIRE_TOKEN", "good")

	places := make([]string, importMaxPlaces+1)
	for i := range places {
		places[i] = fmt.Sprintf(`{"kind":"job","company":"C%d","role":"Dev"}`, i)
	}
	path := filepath.Join(t.TempDir(), "big.json")
	os.WriteFile(path, []byte(`{"version":1,"experience":{"employments":[`+strings.Join(places, ",")+`]}}`), 0o600)

	out, err := run(t, "--api-url", srv.URL, "profile", "import", path)
	if err == nil || !strings.Contains(err.Error(), "call 2 of 2") {
		t.Fatalf("err = %v, want the second call named", err)
	}
	if !strings.Contains(out, fmt.Sprintf("%d added", importMaxPlaces)) {
		t.Errorf("the first call's counts should still be shown:\n%s", out)
	}
}
