package main

import (
	"encoding/json"
	"errors"
	"io"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Repository home operations (issue #1757, stage S8a; design v1 with
// v1.1-v1.3 on #1757): the database side of `repository home --init` and
// `repository set-home`. Every request is read from private stdin with
// exactly its fields (strict decode); every refusal is one message with no
// driver error or input echoed. The refusals a caller acts on end with the
// fixed suffix of the store's named refusal (": chain-exists",
// ": home-unverified", ": no-chain", ": already-home", ": evaluation-home",
// ": not-served", ": connect-plan-active", ": other-active",
// ": plan-unknown", ": plan-aborted", ": plan-done", ": plan-mismatch",
// ": home-changed", ": not-allowed", ": revoked", ": home-work").
//
// inspect-repository-home answers "chain": "none" only from this migrator,
// which knows migration 0105: an older migrator refuses the operation as
// unknown, and the installer never reads that, or any error, as "none"
// (design v1.1 C3).

// Report versions.
const (
	HomeRevisionVersion   = "ai-sdlc.repository-home-revision/v1"
	HomePlanVersion       = "ai-sdlc.repository-home-plan/v1"
	HomeInspectionVersion = "ai-sdlc.repository-home-inspection/v1"
)

// HomeRevisionReport is one recorded revision (genesis or set-home).
type HomeRevisionReport struct {
	Version  string             `json:"version"`
	Revision store.HomeRevision `json:"revision"`
}

// HomePlanReport is one registered or aborted set-home plan.
type HomePlanReport struct {
	Version string               `json:"version"`
	Plan    store.HomePlanRecord `json:"plan"`
}

// HomeInspectionReport is InspectRepositoryHome's snapshot.
type HomeInspectionReport struct {
	Version string `json:"version"`
	store.RepositoryHomeInspection
}

var homeRefusals = map[error]string{
	store.ErrHomeChainExists:       "chain-exists",
	store.ErrHomeUnverified:        "home-unverified",
	store.ErrHomeNoChain:           "no-chain",
	store.ErrHomeAlready:           "already-home",
	store.ErrHomeEvaluation:        "evaluation-home",
	store.ErrHomeNotServed:         "not-served",
	store.ErrHomeConnectPlanActive: "connect-plan-active",
	store.ErrHomePlanOtherActive:   "other-active",
	store.ErrHomePlanUnknown:       "plan-unknown",
	store.ErrHomePlanAborted:       "plan-aborted",
	store.ErrHomePlanDone:          "plan-done",
	store.ErrHomePlanMismatch:      "plan-mismatch",
	store.ErrHomeChanged:           "home-changed",
	store.ErrHomeNotAllowed:        "not-allowed",
	store.ErrHomeRevoked:           "revoked",
	store.ErrHomeWork:              "home-work",
}

// homeRefusal maps a store refusal to denied plus its fixed suffix, or to
// denied alone.
func homeRefusal(denied string, err error) error {
	for named, suffix := range homeRefusals {
		if errors.Is(err, named) {
			return errors.New(denied + ": " + suffix)
		}
	}
	return errors.New(denied)
}

// inspectRepositoryHome reads {"databaseURL","planDigest"} (planDigest may
// be empty) and reports the chain, its head, the plan, the active set-home
// plan, whether a connect plan is active, and the newest served record.
func inspectRepositoryHome(input io.Reader, output io.Writer) error {
	const denied = "repository home inspection denied"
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
	inspection, err := db.InspectRepositoryHome(ctx, request.PlanDigest)
	if err != nil {
		return homeRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(HomeInspectionReport{Version: HomeInspectionVersion, RepositoryHomeInspection: inspection})
}

// recordHomeGenesis reads {"databaseURL","repository","optionsDigest",
// "connectionID","actor","reason"} (connectionID empty for a genesis before
// any connection record) and records the genesis (store.RecordHomeGenesis).
func recordHomeGenesis(input io.Reader, output io.Writer) error {
	const denied = "repository home genesis denied"
	var request struct {
		DatabaseURL   string `json:"databaseURL"`
		Repository    string `json:"repository"`
		OptionsDigest string `json:"optionsDigest"`
		ConnectionID  string `json:"connectionID"`
		Actor         string `json:"actor"`
		Reason        string `json:"reason"`
	}
	if !readConnectRequest(input, 16*1024, []string{"databaseURL", "repository", "optionsDigest", "connectionID", "actor", "reason"}, &request,
		func() string { return request.DatabaseURL }) {
		return errors.New(denied)
	}
	db, ctx, cancel, err := openConnectStore(request.DatabaseURL)
	if err != nil {
		return errors.New(denied)
	}
	defer cancel()
	defer db.Close()
	revision, err := db.RecordHomeGenesis(ctx, store.HomeGenesisRequest{Repository: request.Repository, OptionsDigest: request.OptionsDigest,
		ConnectionID: request.ConnectionID, Actor: request.Actor, Reason: request.Reason})
	if err != nil {
		return homeRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(HomeRevisionReport{Version: HomeRevisionVersion, Revision: revision})
}

// registerHomePlan reads {"databaseURL","planDigest","target","actor"} and
// registers the set-home plan active (store.RegisterHomePlan): the
// set-home's mark phase, before its cluster marker.
func registerHomePlan(input io.Reader, output io.Writer) error {
	const denied = "repository home plan registration denied"
	var request struct {
		DatabaseURL string `json:"databaseURL"`
		PlanDigest  string `json:"planDigest"`
		Target      string `json:"target"`
		Actor       string `json:"actor"`
	}
	if !readConnectRequest(input, 16*1024, []string{"databaseURL", "planDigest", "target", "actor"}, &request, func() string { return request.DatabaseURL }) {
		return errors.New(denied)
	}
	db, ctx, cancel, err := openConnectStore(request.DatabaseURL)
	if err != nil {
		return errors.New(denied)
	}
	defer cancel()
	defer db.Close()
	plan, err := db.RegisterHomePlan(ctx, store.HomePlan{PlanDigest: request.PlanDigest, Target: request.Target, Actor: request.Actor})
	if err != nil {
		return homeRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(HomePlanReport{Version: HomePlanVersion, Plan: plan})
}

// abortHomePlan reads {"databaseURL","planDigest"} and aborts the set-home
// plan (store.AbortHomePlan): rollback, abandon and clear-marker.
func abortHomePlan(input io.Reader, output io.Writer) error {
	const denied = "repository home plan abort denied"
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
	plan, err := db.AbortHomePlan(ctx, request.PlanDigest)
	if err != nil {
		return homeRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(HomePlanReport{Version: HomePlanVersion, Plan: plan})
}

// setRepositoryHome reads {"databaseURL","planDigest","manifestSHA256",
// "optionsDigest"} and records the set-home (store.SetRepositoryHome): the
// set-home's record phase, forward only from here.
func setRepositoryHome(input io.Reader, output io.Writer) error {
	const denied = "repository set-home denied"
	var request struct {
		DatabaseURL    string `json:"databaseURL"`
		PlanDigest     string `json:"planDigest"`
		ManifestSHA256 string `json:"manifestSHA256"`
		OptionsDigest  string `json:"optionsDigest"`
	}
	if !readConnectRequest(input, 16*1024, []string{"databaseURL", "planDigest", "manifestSHA256", "optionsDigest"}, &request,
		func() string { return request.DatabaseURL }) {
		return errors.New(denied)
	}
	db, ctx, cancel, err := openConnectStore(request.DatabaseURL)
	if err != nil {
		return errors.New(denied)
	}
	defer cancel()
	defer db.Close()
	revision, err := db.SetRepositoryHome(ctx, store.SetHomeRequest{PlanDigest: request.PlanDigest, ManifestSHA256: request.ManifestSHA256,
		OptionsDigest: request.OptionsDigest})
	if err != nil {
		return homeRefusal(denied, err)
	}
	return json.NewEncoder(output).Encode(HomeRevisionReport{Version: HomeRevisionVersion, Revision: revision})
}
