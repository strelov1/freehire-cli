package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/strelov1/freehire-cli/internal/client"
)

// profileSections are the three sections of a profile document, in the order the server
// applies them on import.
var profileSections = []string{"experience", "profile", "about"}

// The server takes at most this many places and achievements in one import call. A bigger
// bank is sent in several calls: the experience import only adds, so splitting it is safe.
const (
	importMaxPlaces       = 300
	importMaxAchievements = 3000
)

func newProfileExportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export your profile and experience bank as JSON",
		Long: "Print your profile as one JSON document: `profile` (job-search preferences), " +
			"`about` (headline, summary, years, languages, certifications, education) and " +
			"`experience` (every place with its achievements, each with its provenance). " +
			"Contact details are not included. `profile import` takes the document back.\n\n" +
			"  freehire profile export -o profile.json\n" +
			"  freehire profile export --sections experience > bank.json",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sections, err := sectionsFlag(cmd)
			if err != nil {
				return err
			}
			c, _, err := authedClient(cmd)
			if err != nil {
				return err
			}
			data, err := c.ExportProfile(cmd.Context(), sections)
			if err != nil {
				return err
			}
			path := mustString(cmd, "output")
			doc := append(indentJSON(data), '\n')
			if path == "" || path == "-" {
				_, err := cmd.OutOrStdout().Write(doc)
				return err
			}
			if err := writePrivate(path, doc); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Wrote %s\n", path)
			return nil
		},
	}
	cmd.Flags().StringSlice("sections", nil, "sections to export: profile, about, experience (default all)")
	cmd.Flags().StringP("output", "o", "", "write the document to this file instead of stdout")
	return cmd
}

func newProfileImportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import <file|->",
		Short: "Load a profile document, whole or in parts",
		Long: "Load a document made by `profile export` (or written by hand in the same " +
			"shape) from a file, or from stdin with `-`. Any subset of the sections works, " +
			"and --sections keeps only the named ones from the file.\n\n" +
			"In `profile` and `about` a field in the file REPLACES the stored one and a " +
			"field left out stays. `experience` only adds: a place matches an existing one " +
			"on company and role, achievements already in the bank are skipped, nothing is " +
			"deleted, so running an import twice changes nothing. A bank bigger than one " +
			"call allows is sent in several calls.\n\n" +
			"Achievements imported with a key are recorded as agent_inferred whatever the " +
			"file says: they stay off your CVs until you confirm each one on the site.\n\n" +
			"  freehire profile import profile.json\n" +
			"  freehire profile import --sections experience profile.json",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sections, err := sectionsFlag(cmd)
			if err != nil {
				return err
			}
			raw, err := readDocument(cmd, args[0])
			if err != nil {
				return err
			}
			batches, err := importBatches(raw, sections)
			if err != nil {
				return err
			}
			c, _, err := authedClient(cmd)
			if err != nil {
				return err
			}
			report, err := runImport(cmd, c, batches)
			// A later call can fail after earlier ones landed: show what they did first.
			if report.Calls > 0 {
				if wantJSON(cmd) {
					out, _ := json.Marshal(report)
					printJSON(cmd, out)
				} else {
					printImportReport(cmd, report)
				}
			}
			if err != nil {
				return err
			}
			if len(report.Failed) > 0 {
				return fmt.Errorf("%d section(s) failed to import", len(report.Failed))
			}
			return nil
		},
	}
	cmd.Flags().StringSlice("sections", nil, "import only these sections from the file: profile, about, experience")
	return cmd
}

// sectionsFlag reads --sections and refuses a name the document does not have, so a typo
// does not quietly export or import nothing.
func sectionsFlag(cmd *cobra.Command) ([]string, error) {
	raw, _ := cmd.Flags().GetStringSlice("sections")
	var out []string
	for _, s := range raw {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if !slices.Contains(profileSections, s) {
			return nil, fmt.Errorf("unknown section %q: use profile, about or experience", s)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

func readDocument(cmd *cobra.Command, path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(cmd.InOrStdin())
	}
	return os.ReadFile(path)
}

// importBatches turns a document into the calls that load it. The first call carries the
// header and the profile and about sections; the experience is split across as many calls
// as the server's per-call limits need. With sections set, the others are dropped first.
func importBatches(raw []byte, sections []string) ([]map[string]json.RawMessage, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("the file is not a JSON object: %w", err)
	}
	// An export saved with --json on an older build, or copied from an API response,
	// may still be wrapped in the response envelope.
	if inner, ok := doc["data"]; ok && len(doc) == 1 {
		doc = nil
		if err := json.Unmarshal(inner, &doc); err != nil || doc == nil {
			return nil, fmt.Errorf("the file's `data` is not a JSON object: %v", err)
		}
	}
	if len(sections) > 0 {
		for _, s := range profileSections {
			if !slices.Contains(sections, s) {
				delete(doc, s)
			}
		}
	}
	present := 0
	for _, s := range profileSections {
		if v, ok := doc[s]; ok && string(v) != "null" {
			present++
		}
	}
	if present == 0 {
		return nil, fmt.Errorf("nothing to import: the document has none of the sections profile, about, experience")
	}

	exp, ok := doc["experience"]
	if !ok || string(exp) == "null" {
		return []map[string]json.RawMessage{doc}, nil
	}
	chunks, err := splitExperience(exp)
	if err != nil {
		return nil, err
	}
	first := doc
	first["experience"] = chunks[0]
	batches := []map[string]json.RawMessage{first}
	for _, chunk := range chunks[1:] {
		next := map[string]json.RawMessage{"experience": chunk}
		for _, k := range []string{"format", "version"} {
			if v, ok := doc[k]; ok {
				next[k] = v
			}
		}
		batches = append(batches, next)
	}
	return batches, nil
}

// splitExperience cuts an experience section into pieces within the per-call limits. Places
// stay whole; unplaced achievements are cut wherever the count runs out. Fields of the
// section other than employments and unplaced travel with the first piece.
func splitExperience(raw json.RawMessage) ([]json.RawMessage, error) {
	var exp map[string]json.RawMessage
	if err := json.Unmarshal(raw, &exp); err != nil {
		return nil, fmt.Errorf("`experience` is not a JSON object: %w", err)
	}
	var places []struct {
		Achievements []json.RawMessage `json:"achievements"`
	}
	var placesRaw, unplaced []json.RawMessage
	if v, ok := exp["employments"]; ok && string(v) != "null" {
		if err := json.Unmarshal(v, &placesRaw); err != nil {
			return nil, fmt.Errorf("`experience.employments` is not a list: %w", err)
		}
		if err := json.Unmarshal(v, &places); err != nil {
			return nil, fmt.Errorf("`experience.employments`: %w", err)
		}
	}
	if v, ok := exp["unplaced"]; ok && string(v) != "null" {
		if err := json.Unmarshal(v, &unplaced); err != nil {
			return nil, fmt.Errorf("`experience.unplaced` is not a list: %w", err)
		}
	}
	if len(placesRaw) <= importMaxPlaces && countAchievements(places)+len(unplaced) <= importMaxAchievements {
		return []json.RawMessage{raw}, nil
	}
	placesRaw, counts, err := splitBigPlaces(placesRaw, places)
	if err != nil {
		return nil, err
	}

	type piece struct {
		employments, unplaced []json.RawMessage
		achievements          int
	}
	pieces := []*piece{{}}
	cur := pieces[0]
	open := func() { cur = &piece{}; pieces = append(pieces, cur) }
	for i, p := range placesRaw {
		n := counts[i]
		if len(cur.employments) == importMaxPlaces ||
			(cur.achievements > 0 && cur.achievements+n > importMaxAchievements) {
			open()
		}
		cur.employments = append(cur.employments, p)
		cur.achievements += n
	}
	for _, a := range unplaced {
		if cur.achievements >= importMaxAchievements {
			open()
		}
		cur.unplaced = append(cur.unplaced, a)
		cur.achievements++
	}

	out := make([]json.RawMessage, 0, len(pieces))
	for i, p := range pieces {
		section := map[string]any{"employments": nonNil(p.employments), "unplaced": nonNil(p.unplaced)}
		if i == 0 {
			for k, v := range exp {
				if k != "employments" && k != "unplaced" {
					section[k] = v
				}
			}
		}
		b, err := json.Marshal(section)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// splitBigPlaces turns a place with more achievements than one call takes into several
// copies of it, each with a share of the achievements. The copies match one place on the
// server (company and role), so the achievements all land under it. It returns the places
// and the number of achievements in each.
func splitBigPlaces(raw []json.RawMessage, places []struct {
	Achievements []json.RawMessage `json:"achievements"`
}) ([]json.RawMessage, []int, error) {
	var out []json.RawMessage
	var counts []int
	for i, p := range raw {
		all := places[i].Achievements
		if len(all) <= importMaxAchievements {
			out, counts = append(out, p), append(counts, len(all))
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(p, &fields); err != nil {
			return nil, nil, fmt.Errorf("`experience.employments`: %w", err)
		}
		for start := 0; start < len(all); start += importMaxAchievements {
			part := all[start:min(start+importMaxAchievements, len(all))]
			b, err := json.Marshal(part)
			if err != nil {
				return nil, nil, err
			}
			fields["achievements"] = b
			copyRaw, err := json.Marshal(fields)
			if err != nil {
				return nil, nil, err
			}
			out, counts = append(out, copyRaw), append(counts, len(part))
		}
	}
	return out, counts, nil
}

// writePrivate writes data to path readable by the owner only, also when the file
// already exists with wider permissions: those are narrowed before anything is written.
func writePrivate(path string, data []byte) error {
	// Truncate only once the mode is narrowed, so a file we cannot chmod keeps its contents.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func countAchievements(places []struct {
	Achievements []json.RawMessage `json:"achievements"`
}) int {
	n := 0
	for _, p := range places {
		n += len(p.Achievements)
	}
	return n
}

func nonNil(v []json.RawMessage) []json.RawMessage {
	if v == nil {
		return []json.RawMessage{}
	}
	return v
}

// importReport is the server's report on one import call, and the sum over several.
type importReport struct {
	Imported        []string          `json:"imported"`
	Failed          map[string]string `json:"failed,omitempty"`
	NotInDictionary []string          `json:"not_in_dictionary,omitempty"`
	Truncated       []string          `json:"truncated,omitempty"`
	Experience      *importCounters   `json:"experience,omitempty"`
	// Calls is how many requests the import took; it is 1 unless the bank was split.
	Calls int `json:"calls"`
}

type importCounters struct {
	EmploymentsCreated  int `json:"employments_created"`
	EmploymentsMatched  int `json:"employments_matched"`
	AchievementsCreated int `json:"achievements_created"`
	AchievementsSkipped int `json:"achievements_skipped"`
}

// runImport sends the batches in order and sums their reports. It stops at the first call
// that fails outright or whose experience failed: what landed so far stays, and since the
// experience import only adds, running the same command again resumes where it stopped.
func runImport(cmd *cobra.Command, c *client.Client, batches []map[string]json.RawMessage) (importReport, error) {
	var total importReport
	for i, batch := range batches {
		body, err := json.Marshal(batch)
		if err != nil {
			return total, err
		}
		data, err := c.ImportProfile(cmd.Context(), body)
		if err != nil {
			if i == 0 {
				return total, err
			}
			return total, fmt.Errorf("call %d of %d: %w (the earlier calls landed; running the import again is safe)", i+1, len(batches), err)
		}
		var r importReport
		if err := json.Unmarshal(data, &r); err != nil {
			return total, fmt.Errorf("decode import report: %w", err)
		}
		total.merge(r)
		if _, failed := r.Failed["experience"]; failed {
			break
		}
	}
	return total, nil
}

func (t *importReport) merge(r importReport) {
	t.Calls++
	t.Imported = appendNew(t.Imported, r.Imported)
	for k, v := range r.Failed {
		if t.Failed == nil {
			t.Failed = map[string]string{}
		}
		t.Failed[k] = v
	}
	t.NotInDictionary = appendNew(t.NotInDictionary, r.NotInDictionary)
	t.Truncated = appendNew(t.Truncated, r.Truncated)
	if e := r.Experience; e != nil {
		if t.Experience == nil {
			t.Experience = &importCounters{}
		}
		t.Experience.EmploymentsCreated += e.EmploymentsCreated
		t.Experience.EmploymentsMatched += e.EmploymentsMatched
		t.Experience.AchievementsCreated += e.AchievementsCreated
		t.Experience.AchievementsSkipped += e.AchievementsSkipped
	}
}

func appendNew(dst, src []string) []string {
	for _, s := range src {
		if !slices.Contains(dst, s) {
			dst = append(dst, s)
		}
	}
	return dst
}

func printImportReport(cmd *cobra.Command, r importReport) {
	out := cmd.OutOrStdout()
	if len(r.Imported) > 0 {
		fmt.Fprintf(out, "Imported:   %s\n", strings.Join(r.Imported, ", "))
	}
	if e := r.Experience; e != nil {
		fmt.Fprintf(out, "Places:     %d added, %d matched existing\n", e.EmploymentsCreated, e.EmploymentsMatched)
		fmt.Fprintf(out, "Evidence:   %d added, %d already in the bank\n", e.AchievementsCreated, e.AchievementsSkipped)
	}
	if r.Calls > 1 {
		fmt.Fprintf(out, "Calls:      %d (the bank was sent in parts)\n", r.Calls)
	}
	if len(r.NotInDictionary) > 0 {
		fmt.Fprintf(out, "Not saved, unknown skills: %s\n", strings.Join(r.NotInDictionary, ", "))
	}
	if len(r.Truncated) > 0 {
		fmt.Fprintf(out, "Shortened:  %s\n", strings.Join(r.Truncated, ", "))
	}
	for _, s := range profileSections {
		if why, ok := r.Failed[s]; ok {
			fmt.Fprintf(out, "Failed:     %s: %s\n", s, why)
		}
	}
}

// indentJSON pretty-prints data for a file, keeping the key order and falling back to the
// bytes as they are if they do not indent.
func indentJSON(data json.RawMessage) []byte {
	var buf bytes.Buffer
	if json.Indent(&buf, data, "", "  ") != nil {
		return data
	}
	return buf.Bytes()
}
