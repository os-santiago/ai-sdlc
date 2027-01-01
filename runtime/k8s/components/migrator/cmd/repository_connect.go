package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Repository connect operations (issue #1757, stage S7a; design v4 §2.3,
// §2.7 and v5): the database side of `repository connect`. Every request
// is read from private stdin; every refusal is one message with no driver
// error or input echoed. The refusals a caller acts on end with the fixed
// suffix of the store's named refusal (": not-unbound", ": other-active",
// ": plan-unknown", ": plan-aborted", ": plan-connected",
// ": plan-mismatch", ": unbound-changed", ": binding", ": not-allowed",
// ": revoked", ": home-plan-active"),
// and connect-repository adds ": not-frozen-variant" for a policy pair that
// is not one policy frozen and unfrozen.

// Report versions.
const (
	ConnectPlanVersion       = "ai-sdlc.repository-connect-plan/v1"
	ConnectInspectionVersion = "ai-sdlc.repository-connect-inspection/v1"
	ConnectRepositoryVersion = "ai-sdlc.repository-connect/v1"
	PolicyRevisionVersion    = "ai-sdlc.policy-revision/v1"
	BindingDigestsVersion    = "ai-sdlc.binding-digests/v1"
)

// ConnectPlanReport is one registered or aborted plan.
type ConnectPlanReport struct {
	Version string                  `json:"version"`
	Plan    store.ConnectPlanRecord `json:"plan"`
}

// ConnectInspectionReport is InspectConnectPlan's snapshot.
type ConnectInspectionReport struct {
	Version string `json:"version"`
	store.ConnectPlanInspection
}

// ConnectRepositoryReport is what one connect recorded: the connected row
// and its binding, the frozen policy revision it replaced, and whether an
// earlier attempt had recorded it already.
type ConnectRepositoryReport struct {
	Version           string `json:"version"`
	State             string `json:"state"`
	ConnectionID      string `json:"connectionID"`
	Repository        string `json:"repository"`
	AuthorityRevision string `json:"authorityRevision"`
	FrozenRevision    string `json:"frozenRevision"`
	ProjectSHA256     string `json:"projectSHA256"`
	IntakeDigest      string `json:"intakeDigest"`
	Recovered         bool   `json:"recovered"`
}

// PolicyRevisionReport is policy-revision's answer: the revision Go
// computes for a policy document (authority.Policy.Revision, which covers
// freeze), and the fields a caller checks next to it.
type PolicyRevisionReport struct {
	Version       string `json:"version"`
	Revision      string `json:"revision"`
	Repository    string `json:"repository"`
	ProjectSHA256 string `json:"projectSHA256"`
	Freeze        bool   `json:"freeze"`
}

var connectRefusals = map[error]string{
	store.ErrConnectPlanNotUnbound:     "not-unbound",
	store.ErrConnectPlanOtherActive:    "other-active",
	store.ErrConnectPlanUnknown:        "plan-unknown",
	store.ErrConnectPlanAborted:        "plan-aborted",
	store.ErrConnectPlanConnected:      "plan-connected",
	store.ErrConnectPlanMismatch:       "plan-mismatch",
	store.ErrConnectPlanUnboundChanged: "unbound-changed",
	store.ErrConnectBinding:            "binding",
	store.ErrConnectNotAllowed:         "not-allowed",
	store.ErrConnectRevoked:            "revoked",
	store.ErrConnectPlanHomeActive:     "home-plan-active",
}

// connectRefusal maps a store refusal to denied plus its fixed suffix, or
// to denied alone.
func connectRefusal(denied string, err error) error {
	for named, suffix := range connectRefusals {
		if errors.Is(err, named) {
			return errors.New(denied + ": " + suffix)
		}
	}
	return errors.New(denied)
}

// readConnectRequest reads one bounded JSON request with exactly fields
// into value; the database URL must be set.
func readConnectRequest(input io.Reader, limit int64, fields []string, value any, databaseURL func() string) bool {
	raw, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || int64(len(raw)) > limit || !exactInstallFields(raw, fields, nil) || authority.DecodeStrict(raw, value) != nil {
		return false
	}
	if databaseURL == nil {
		return true
	}
	url := databaseURL()
	return url != "" && len(url) <= 8192
}

func openConnectStore(databaseURL string) (*store.DB, context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	db, err := store.Open(ctx, databaseURL)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	return db, ctx, cancel, nil
}

// registerConnectPlan reads {"databaseURL","planDigest","source","target"}
// and registers the plan active (store.RegisterConnectPlan): the connect's
// mark phase, before its cluster marker.
func registerConnectPlan(input io.Reader, output io.Writer) error {
	const denied = "repository connect plan registration denied"
	var request struct {
		DatabaseURL string `json:"databaseURL"`
		PlanDigest  string `json:"planDigest"`
		Source      string `json:"source"`
		Target      string `json:"target"`
	}
	if !readConnectRequest(input, 16*1024, []string{"databaseURL", "planDigest", "source", "target"}, &request, func() string { return request.DatabaseURL }) {
		return errors.New(denied)
	}
	db, ctx, cancel, err := openConnectStore(request.DatabaseURL)
	if err != nil {
		return errors.New(denied)
	}
	defer cancel()
	defer db.Close()
	plan, err := db.RegisterConnectPlan(ctx, store.ConnectPlan{PlanDigest: request.PlanDigest, Source: request.Source, Target: request.Target})
	if err != nil {
		return connectRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(ConnectPlanReport{Version: ConnectPlanVersion, Plan: plan})
}

// abortConnectPlan reads {"databaseURL","planDigest"} and aborts the active
// plan (store.AbortConnectPlan): rollback, abandon and clear-marker.
func abortConnectPlan(input io.Reader, output io.Writer) error {
	const denied = "repository connect plan abort denied"
	var request struct {
		DatabaseURL string `json:"databaseURL"`
		PlanDigest  string `json:"planDigest"`
	}
	if !readConnectRequest(input, 16*1024, []string{"databaseURL", "planDigest"}, &request, func() string { return request.DatabaseURL }) {
		return errors.New(denied)
	}
	db, ctx, cancel, err := openConnectStore(request.DatabaseURL)
	if err != nil {
		return errors.New(denied)
	}
	defer cancel()
	defer db.Close()
	plan, err := db.AbortConnectPlan(ctx, request.PlanDigest)
	if err != nil {
		return connectRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(ConnectPlanReport{Version: ConnectPlanVersion, Plan: plan})
}

// inspectConnectPlan reads {"databaseURL","planDigest"} and reports the
// plan, the active plan and the newest connected-or-unbound record
// (store.InspectConnectPlan): the connect's barrier before every effectful
// phase.
func inspectConnectPlan(input io.Reader, output io.Writer) error {
	const denied = "repository connect plan inspection denied"
	var request struct {
		DatabaseURL string `json:"databaseURL"`
		PlanDigest  string `json:"planDigest"`
	}
	if !readConnectRequest(input, 16*1024, []string{"databaseURL", "planDigest"}, &request, func() string { return request.DatabaseURL }) {
		return errors.New(denied)
	}
	db, ctx, cancel, err := openConnectStore(request.DatabaseURL)
	if err != nil {
		return errors.New(denied)
	}
	defer cancel()
	defer db.Close()
	inspection, err := db.InspectConnectPlan(ctx, request.PlanDigest)
	if err != nil {
		return connectRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(ConnectInspectionReport{Version: ConnectInspectionVersion, ConnectPlanInspection: inspection})
}

// decodePolicy decodes and validates one policy document.
func decodePolicy(raw string) (authority.Policy, bool) {
	var policy authority.Policy
	if authority.DecodeStrict([]byte(raw), &policy) != nil || policy.Validate() != nil {
		return authority.Policy{}, false
	}
	return policy, true
}

// freezeVariant reports whether frozen and policy are one policy document,
// frozen and not: as generic JSON objects (not parsed structs, so a field
// the struct does not know still counts), every key but "freeze" is equal,
// frozen's freeze is true, and policy's is false or absent.
func freezeVariant(frozen, policy string) bool {
	generic := func(raw string) (map[string]any, bool) {
		decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
		decoder.UseNumber()
		var document map[string]any
		if decoder.Decode(&document) != nil || document == nil || decoder.More() {
			return nil, false
		}
		return document, true
	}
	a, okA := generic(frozen)
	b, okB := generic(policy)
	if !okA || !okB || a["freeze"] != true {
		return false
	}
	if value, present := b["freeze"]; present && value != false {
		return false
	}
	delete(a, "freeze")
	delete(b, "freeze")
	return reflect.DeepEqual(a, b)
}

// connectRepository reads {"databaseURL","planDigest","frozenPolicyJSON",
// "policyJSON","intakeConfigJSON"}: the frozen policy the connect installed
// until its record, the same policy unfrozen as verify will install it, and
// the installed intake configuration. The repository and every digest are
// derived here from those documents (authority.Policy.Revision for both
// policies, intake.Config.Digest), never supplied, and
// store.ConnectRepository records the connection under the active plan.
func connectRepository(input io.Reader, output io.Writer) error {
	const denied = "repository connect denied"
	var request struct {
		DatabaseURL      string `json:"databaseURL"`
		PlanDigest       string `json:"planDigest"`
		FrozenPolicyJSON string `json:"frozenPolicyJSON"`
		PolicyJSON       string `json:"policyJSON"`
		IntakeConfigJSON string `json:"intakeConfigJSON"`
		ManifestSHA256   string `json:"manifestSHA256"`
	}
	if !readConnectRequest(input, 512*1024, []string{"databaseURL", "planDigest", "frozenPolicyJSON", "policyJSON", "intakeConfigJSON", "manifestSHA256"}, &request,
		func() string { return request.DatabaseURL }) {
		return errors.New(denied)
	}
	frozen, okFrozen := decodePolicy(request.FrozenPolicyJSON)
	policy, okPolicy := decodePolicy(request.PolicyJSON)
	if !okFrozen || !okPolicy {
		return errors.New(denied)
	}
	if !freezeVariant(request.FrozenPolicyJSON, request.PolicyJSON) {
		return errors.New(denied + ": not-frozen-variant")
	}
	var config intake.Config
	if authority.DecodeStrict([]byte(request.IntakeConfigJSON), &config) != nil || config.Validate(policy.Repository) != nil {
		return errors.New(denied)
	}
	db, ctx, cancel, err := openConnectStore(request.DatabaseURL)
	if err != nil {
		return errors.New(denied)
	}
	defer cancel()
	defer db.Close()
	result, err := db.ConnectRepository(ctx, store.ConnectRequest{PlanDigest: request.PlanDigest, Repository: policy.Repository,
		AuthorityRevision: policy.Revision(), FrozenRevision: frozen.Revision(), ProjectSHA256: policy.ProjectSHA256, IntakeDigest: config.Digest(),
		ManifestSHA256: request.ManifestSHA256})
	if err != nil {
		return connectRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(ConnectRepositoryReport{Version: ConnectRepositoryVersion, State: store.RepositoryConnected,
		ConnectionID: result.ConnectionID, Repository: result.Connection.Repository, AuthorityRevision: result.Connection.AuthorityRevision,
		FrozenRevision: frozen.Revision(), ProjectSHA256: result.Connection.ProjectSHA256, IntakeDigest: result.Connection.IntakeDigest,
		Recovered: result.Recovered})
}

// policyRevision reads {"policyJSON"} and reports the revision Go computes
// for it (no database): the connect compares Go's revision with the
// database rows' instead of re-implementing it.
func policyRevision(input io.Reader, output io.Writer) error {
	const denied = "policy revision denied"
	var request struct {
		PolicyJSON string `json:"policyJSON"`
	}
	if !readConnectRequest(input, 256*1024, []string{"policyJSON"}, &request, nil) {
		return errors.New(denied)
	}
	policy, ok := decodePolicy(request.PolicyJSON)
	if !ok || strings.TrimSpace(policy.Repository) == "" {
		return errors.New(denied)
	}
	return json.NewEncoder(output).Encode(PolicyRevisionReport{Version: PolicyRevisionVersion, Revision: policy.Revision(),
		Repository: policy.Repository, ProjectSHA256: policy.ProjectSHA256, Freeze: policy.Freeze})
}

// BindingDigestsReport is binding-digests' answer (#1757 S7c): the
// digests the database records for a binding, computed by Go from the
// installed documents, so the installer compares them with a connection
// record without re-implementing either (design v4 L3, v5 V2).
type BindingDigestsReport struct {
	Version       string `json:"version"`
	Revision      string `json:"revision"`
	Repository    string `json:"repository"`
	ProjectSHA256 string `json:"projectSHA256"`
	Freeze        bool   `json:"freeze"`
	IntakeDigest  string `json:"intakeDigest"`
}

// bindingDigests reads {"policyJSON","intakeConfigJSON"} (no database) and
// reports authority.Policy.Revision and intake.Config.Digest, the values a
// connection record stores, for an intake configuration valid for the
// policy's repository.
func bindingDigests(input io.Reader, output io.Writer) error {
	const denied = "binding digests denied"
	var request struct {
		PolicyJSON       string `json:"policyJSON"`
		IntakeConfigJSON string `json:"intakeConfigJSON"`
	}
	if !readConnectRequest(input, 512*1024, []string{"policyJSON", "intakeConfigJSON"}, &request, nil) {
		return errors.New(denied)
	}
	policy, ok := decodePolicy(request.PolicyJSON)
	if !ok || strings.TrimSpace(policy.Repository) == "" {
		return errors.New(denied)
	}
	var config intake.Config
	if authority.DecodeStrict([]byte(request.IntakeConfigJSON), &config) != nil || config.Validate(policy.Repository) != nil {
		return errors.New(denied)
	}
	return json.NewEncoder(output).Encode(BindingDigestsReport{Version: BindingDigestsVersion, Revision: policy.Revision(),
		Repository: policy.Repository, ProjectSHA256: policy.ProjectSHA256, Freeze: policy.Freeze, IntakeDigest: config.Digest()})
}
