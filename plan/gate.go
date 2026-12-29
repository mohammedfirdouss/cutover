// Package plan turns untrusted SQL, from a person or a model, into statements that are safe to run.
package plan

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	pg "github.com/wasilibs/go-pgquery"
)

const maxSQL = 4000

var (
	migrationStatements = []string{"AlterTableStmt", "RenameStmt", "IndexStmt", "DropStmt", "UpdateStmt"}
	trafficStatements   = []string{"SelectStmt", "InsertStmt", "UpdateStmt", "DeleteStmt"}

	alterations = []string{"AT_AddColumn", "AT_ColumnDefault", "AT_DropNotNull", "AT_SetNotNull", "AT_DropColumn",
		"AT_AddConstraint", "AT_ValidateConstraint", "AT_DropConstraint", "AT_AlterColumnType", "AT_AddIndexConstraint"}
	renames = []string{"OBJECT_COLUMN", "OBJECT_TABCONSTRAINT", "OBJECT_INDEX"}

	// Functions an expression may call. None can wait, read files or change settings.
	Functions = []string{"abs", "avg", "btrim", "ceil", "concat", "count", "floor", "generate_series", "left", "length", "lower", "ltrim",
		"max", "md5", "min", "mod", "now", "random", "replace", "right", "round", "rtrim", "split_part", "substr", "substring", "sum", "trim", "upper"}

	ident = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
)

// Migration checks one schema-change statement and returns it re-printed from its syntax tree.
func Migration(sql string) (string, error) { return check(sql, migrationStatements) }

// Traffic checks one statement of an attack's session.
func Traffic(sql string) (string, error) { return check(sql, trafficStatements) }

func check(sql string, allowed []string) (string, error) {
	if len(sql) > maxSQL {
		return "", fmt.Errorf("statement is longer than %d characters", maxSQL)
	}
	tree, err := pg.Parse(sql)
	if err != nil {
		return "", fmt.Errorf("syntax error in %q: %w", short(sql), err)
	}
	if len(tree.Stmts) != 1 {
		return "", fmt.Errorf("expected one statement, got %d: %q", len(tree.Stmts), short(sql))
	}
	text, err := pg.ParseToJSON(sql)
	if err != nil {
		return "", err
	}
	var doc struct {
		Stmts []struct {
			Stmt map[string]any `json:"stmt"`
		} `json:"stmts"`
	}
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		return "", err
	}
	for kind := range doc.Stmts[0].Stmt {
		if !slices.Contains(allowed, kind) {
			return "", fmt.Errorf("%s is not allowed here: %q", strings.TrimSuffix(kind, "Stmt"), short(sql))
		}
	}
	if err := walk(doc.Stmts[0].Stmt, allowed); err != nil {
		return "", fmt.Errorf("%w: %q", err, short(sql))
	}
	return pg.Deparse(tree)
}

func walk(node any, allowed []string) error {
	switch n := node.(type) {
	case []any:
		for _, v := range n {
			if err := walk(v, allowed); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, v := range n {
			if err := checkNode(key, v, allowed); err != nil {
				return err
			}
			if err := walk(v, allowed); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkNode(key string, v any, allowed []string) error {
	body, _ := v.(map[string]any)
	switch {
	case key == "intoClause":
		return fmt.Errorf("SELECT INTO is not allowed")
	case key == "schemaname" && v != "public":
		return fmt.Errorf("schema %v is not allowed", v)
	case key == "relname" && strings.HasPrefix(fmt.Sprint(v), "pg_"):
		return fmt.Errorf("system table %v is not allowed", v)
	case key == "FuncCall":
		var name string
		if parts, ok := body["funcname"].([]any); ok && len(parts) > 0 {
			name = str(parts[len(parts)-1])
		}
		if !slices.Contains(Functions, name) {
			return fmt.Errorf("function %s is not allowed", name)
		}
	case key == "AlterTableCmd":
		if kind := fmt.Sprint(body["subtype"]); !slices.Contains(alterations, kind) {
			return fmt.Errorf("ALTER TABLE action %s is not allowed", strings.TrimPrefix(kind, "AT_"))
		}
	case key == "AlterTableStmt" && body["objtype"] != "OBJECT_TABLE":
		return fmt.Errorf("only tables can be altered")
	case key == "RenameStmt":
		if kind := fmt.Sprint(body["renameType"]); !slices.Contains(renames, kind) {
			return fmt.Errorf("renaming %s is not allowed", strings.TrimPrefix(kind, "OBJECT_"))
		}
	case key == "DropStmt" && body["removeType"] != "OBJECT_INDEX":
		return fmt.Errorf("only indexes can be dropped")
	case key[0] >= 'A' && key[0] <= 'Z' && strings.HasSuffix(key, "Stmt") && !slices.Contains(allowed, key) && !slices.Contains(trafficStatements, key):
		return fmt.Errorf("nested %s is not allowed", key)
	}
	return nil
}

// str reads a parser string node: {"String":{"sval":"x"}}.
func str(node any) string {
	outer, _ := node.(map[string]any)
	inner, _ := outer["String"].(map[string]any)
	s, _ := inner["sval"].(string)
	return s
}

func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}
