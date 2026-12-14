package store

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
)

// The intake learns only whether the admission controller's plan-admission
// hand-off of one event is exhausted, through a SECURITY DEFINER helper that
// only the intake may execute (migration 0072); it reads no row of another
// producer's outbox.
func TestIntakePlanAdmissionHelperIsTheOnlyOutboxReadOfTheIntake(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	roles := repairRoles(t, db)
	passwords := map[string]string{}
	for component := range componentTables {
		passwords[component] = strings.ReplaceAll(component, "-", "_") + strings.Repeat("x", 40)
	}
	u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	role, _ := ComponentRole("intake")
	u.User = url.UserPassword(role, passwords["intake"])
	intake, err := Open(ctx, u.String())
	if err != nil {
		t.Fatal("intake connection failed")
	}
	t.Cleanup(func() { _ = intake.Close() })
	event := "issue-" + strings.Repeat("e", 64)
	if _, err := db.Pool.ExecContext(ctx, `DELETE FROM authorized_outbox WHERE event_id IN ($1,$2)`, "admission-"+event, event); err != nil {
		t.Fatal(err)
	}
	exhausted := func() bool {
		t.Helper()
		var v bool
		if err := intake.Pool.QueryRowContext(ctx, `SELECT public.intake_plan_admission_exhausted($1)`, "admission-"+event).Scan(&v); err != nil {
			t.Fatal("intake helper denied", err)
		}
		return v
	}
	if exhausted() {
		t.Fatal("a missing hand-off reads as exhausted")
	}
	if _, err := db.Pool.ExecContext(ctx, `INSERT INTO authorized_outbox(producer,event_id,target,operation,receipt,payload,attempts,exhausted) VALUES('admission-controller',$1,'orchestrator','plan-admission','{}','\x01',8,true)`, "admission-"+event); err != nil {
		t.Fatal(err)
	}
	if !exhausted() {
		t.Fatal("an exhausted hand-off reads as live")
	}
	// Another operation of the same producer is not answered.
	if _, err := db.Pool.ExecContext(ctx, `UPDATE authorized_outbox SET operation='other' WHERE event_id=$1`, "admission-"+event); err != nil {
		t.Fatal(err)
	}
	if exhausted() {
		t.Fatal("the helper answered for another operation")
	}
	// The row itself stays invisible to the intake.
	var visible int
	if err := intake.Pool.QueryRowContext(ctx, `SELECT count(*) FROM authorized_outbox WHERE producer='admission-controller'`).Scan(&visible); err != nil || visible != 0 {
		t.Fatal("the intake reads the admission controller's outbox", visible, err)
	}
	for _, other := range roles {
		_, err := other.Pool.ExecContext(ctx, `SELECT public.intake_plan_admission_exhausted($1)`, "admission-"+event)
		requireSQLState(t, err, "42501")
		_, err = other.Pool.ExecContext(ctx, `CREATE OR REPLACE FUNCTION public.intake_plan_admission_exhausted(text) RETURNS boolean LANGUAGE sql AS 'SELECT true'`)
		requireSQLState(t, err, "42501")
	}
	var valid bool
	if err := db.Pool.QueryRowContext(ctx, `SELECT p.prosecdef AND p.provolatile='v'
 AND p.proconfig=ARRAY['search_path=pg_catalog'] AND p.proowner=c.relowner
 AND pg_get_userbyid(p.proowner) NOT LIKE 'aisdlc_%'
 AND NOT EXISTS(SELECT 1 FROM aclexplode(p.proacl) a WHERE a.grantee=0 AND a.privilege_type='EXECUTE')
 AND (SELECT array_agg(pg_get_userbyid(a.grantee)) FROM aclexplode(p.proacl) a WHERE a.privilege_type='EXECUTE' AND a.grantee<>p.proowner)=ARRAY['aisdlc_intake']::name[]
 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
 JOIN pg_class c ON c.oid='public.authorized_outbox'::regclass
 WHERE n.nspname='public' AND p.proname='intake_plan_admission_exhausted'`).Scan(&valid); err != nil || !valid {
		t.Fatal("helper ownership or execute privilege differs", err)
	}
}
