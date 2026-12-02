package store

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// expectedDeliveryGrants parses deliveryPrivileges into table-level and
// column-level privileges.
func expectedDeliveryGrants(t *testing.T) (tables, columns []string) {
	t.Helper()
	grant := regexp.MustCompile(`^GRANT ([A-Z]+)(?:\(([a-z0-9_,]+)\))? ON ([a-z0-9_,]+) TO aisdlc_delivery_controller$`)
	for _, statement := range deliveryPrivileges {
		m := grant.FindStringSubmatch(statement)
		if m == nil {
			t.Fatal("unparsed grant", statement)
		}
		for _, table := range strings.Split(m[3], ",") {
			if m[2] == "" {
				tables = append(tables, table+"."+m[1])
				continue
			}
			for _, column := range strings.Split(m[2], ",") {
				columns = append(columns, table+"."+column+"."+m[1])
			}
		}
	}
	sort.Strings(tables)
	sort.Strings(columns)
	return tables, columns
}

// The provisioned role holds exactly deliveryPrivileges: no table, column
// or privilege more, and removing the credential withdraws them all.
func TestDeliveryControllerHoldsExactlyItsPrivileges(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	passwords := map[string]string{}
	for component := range componentTables {
		passwords[component] = strings.ReplaceAll(component, "-", "_") + strings.Repeat("x", 40)
	}
	passwords[DeliveryControllerComponent] = "delivery_controller" + strings.Repeat("x", 40)
	if err := db.ProvisionRolesForMerge(ctx, passwords, "verification", true, true, true); err != nil {
		t.Fatal(err)
	}
	actual := func() (tables, columns []string) {
		rows, err := db.Pool.Query(`SELECT table_name||'.'||privilege_type FROM information_schema.role_table_grants WHERE grantee=$1 AND table_schema='public' ORDER BY 1`, DeliveryControllerRole)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			tables = append(tables, v)
		}
		rows.Close()
		rows, err = db.Pool.Query(`SELECT c.table_name||'.'||c.column_name||'.'||c.privilege_type FROM information_schema.column_privileges c
 WHERE c.grantee=$1 AND c.table_schema='public' AND NOT EXISTS(SELECT 1 FROM information_schema.role_table_grants g
 WHERE g.grantee=c.grantee AND g.table_schema='public' AND g.table_name=c.table_name AND g.privilege_type=c.privilege_type) ORDER BY 1`, DeliveryControllerRole)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			columns = append(columns, v)
		}
		rows.Close()
		sort.Strings(tables)
		sort.Strings(columns)
		return tables, columns
	}
	wantTables, wantColumns := expectedDeliveryGrants(t)
	gotTables, gotColumns := actual()
	if !slices.Equal(gotTables, wantTables) || !slices.Equal(gotColumns, wantColumns) {
		t.Fatalf("table grants %v want %v\ncolumn grants %v want %v", gotTables, wantTables, gotColumns, wantColumns)
	}
	// Effective privileges too (PUBLIC or any other path included): the
	// role reaches no table outside its grants, with no privilege more.
	effective := func() []string {
		rows, err := db.Pool.Query(`SELECT c.relname||'.'||p FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
 CROSS JOIN unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']) p
 WHERE n.nspname='public' AND c.relkind='r' AND (has_table_privilege($1, c.oid, p) OR (p IN ('SELECT','INSERT','UPDATE','REFERENCES')
   AND has_any_column_privilege($1, c.oid, p))) ORDER BY 1`, DeliveryControllerRole)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			out = append(out, v)
		}
		return out
	}
	wantEffective := map[string]bool{}
	for _, g := range wantTables {
		wantEffective[g] = true
	}
	for _, g := range wantColumns {
		parts := strings.Split(g, ".")
		wantEffective[parts[0]+"."+parts[2]] = true
	}
	var want []string
	for g := range wantEffective {
		want = append(want, g)
	}
	sort.Strings(want)
	if got := effective(); !slices.Equal(got, want) {
		t.Fatalf("effective privileges %v want %v", got, want)
	}
	var login bool
	if err := db.Pool.QueryRow(`SELECT rolcanlogin FROM pg_roles WHERE rolname=$1`, DeliveryControllerRole).Scan(&login); err != nil || !login {
		t.Fatal("role cannot log in", err)
	}
	delete(passwords, DeliveryControllerComponent)
	if err := db.ProvisionRolesForMerge(ctx, passwords, "verification", true, true, true); err != nil {
		t.Fatal(err)
	}
	if gotTables, gotColumns = actual(); len(gotTables) != 0 || len(gotColumns) != 0 {
		t.Fatal("a removed credential kept grants", gotTables, gotColumns)
	}
	if got := effective(); len(got) != 0 {
		t.Fatal("a removed credential kept effective privileges", got)
	}
	if err := db.Pool.QueryRow(`SELECT rolcanlogin FROM pg_roles WHERE rolname=$1`, DeliveryControllerRole).Scan(&login); err != nil || login {
		t.Fatal("a removed credential can still log in", err)
	}
}

// The partial unique index admits one claimed run per module, whoever
// writes it, and any number of queued or finished ones.
func TestDeliveryOneClaimIndex(t *testing.T) {
	db := testDB(t)
	tx, err := db.Pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	insert := func(id, merge, state string) error {
		token, until := "NULL", "NULL"
		if state == "claimed" {
			token, until = "gen_random_uuid()", "clock_timestamp()+interval '1 minute'"
		}
		_, err := tx.Exec(`SAVEPOINT row`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,claim_token,claim_until)
 VALUES('delivery-'||repeat($1,64),'merge-'||repeat($2,64),'rest-villains','o/r',1,repeat('c',40),repeat('d',64),clock_timestamp(),$3,`+token+`,`+until+`)`, id, merge, state)
		if err != nil {
			tx.Exec(`ROLLBACK TO SAVEPOINT row`)
		}
		return err
	}
	for _, step := range []struct {
		id, merge, state string
		ok               bool
	}{{"1", "a", "queued", true}, {"2", "b", "queued", true}, {"3", "c", "claimed", true}, {"4", "e", "claimed", false}} {
		if err := insert(step.id, step.merge, step.state); (err == nil) != step.ok {
			t.Fatal(step, err)
		} else if err != nil && !strings.Contains(err.Error(), "delivery_runs_one_claim") {
			t.Fatal("another constraint refused it", err)
		}
	}
}
