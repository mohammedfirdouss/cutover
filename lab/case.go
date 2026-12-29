// Package lab rehearses a migration plan against a throwaway Postgres database
// under live traffic and judges it. It knows nothing about models or runs.
package lab

import (
	"embed"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"regexp"

	"cutover/plan"
)

//go:embed cases/*.json
var caseFiles embed.FS

// App is how one version of the application uses the database.
type App struct {
	Table  string `json:"table"`
	Column string `json:"column"`
	Insert string `json:"insert"`
}

// Case is one migration with the schema, data and app it applies to. Case files are trusted: they are ours or the operator's.
type Case struct {
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Seed     string   `json:"seed"`
	Change   string   `json:"change"`
	Tables   []string `json:"tables"`
	Rows     int      `json:"rows"`
	Old      App      `json:"old"`
	New      App      `json:"new"`
	Original string   `json:"original"` // SQL for the value a seeded row should end with in the new column
	Value    string   `json:"value"`    // kind of value the app writes: email, int or text
}

var caseName = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

func ParseCase(data []byte) (Case, error) {
	var c Case
	if err := json.Unmarshal(data, &c); err != nil {
		return c, err
	}
	if !caseName.MatchString(c.Name) || c.Rows < 1000 || len(c.Tables) == 0 {
		return c, fmt.Errorf("case %q needs a simple name, at least 1000 rows and its tables", c.Name)
	}
	if _, err := plan.Migration(c.Change); err != nil {
		return c, fmt.Errorf("case %s: %w", c.Name, err)
	}
	return c, nil
}

// Cases returns the built-in cases by name.
func Cases() (map[string]Case, error) {
	files, err := caseFiles.ReadDir("cases")
	if err != nil {
		return nil, err
	}
	out := map[string]Case{}
	for _, f := range files {
		data, err := caseFiles.ReadFile(path.Join("cases", f.Name()))
		if err != nil {
			return nil, err
		}
		c, err := ParseCase(data)
		if err != nil {
			return nil, err
		}
		out[c.Name] = c
	}
	return out, nil
}

func (c Case) value() any {
	switch c.Value {
	case "email":
		return fmt.Sprintf("c%d@example.com", rand.Int63())
	case "int":
		return rand.Int31()
	default:
		return fmt.Sprintf("v%d", rand.Int63())
	}
}

// CasesIn reads case files from a folder, in file-name order.
func CasesIn(dir string) ([]Case, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		return nil, fmt.Errorf("no cases in %s: %v", dir, err)
	}
	var out []Case
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		c, err := ParseCase(data)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}
