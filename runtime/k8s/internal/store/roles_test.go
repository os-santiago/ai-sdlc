package store

import (
	"context"
	"strings"
	"testing"
)

func TestSharedComponentPasswordsFailBeforeDatabaseAccess(t *testing.T) {
	passwords := map[string]string{}
	for component := range componentTables {
		passwords[component] = component + strings.Repeat("x", 40)
	}
	passwords["worker"] = passwords["intake"]
	// No pool exists: rejection must precede any SQL or credential mutation.
	db := &DB{}
	if err := db.ProvisionRoles(context.Background(), passwords); err == nil {
		t.Fatal("shared component credential accepted")
	}
}

func TestFlowConsoleCredentialIsOptionalDistinctAndNeverAComponent(t *testing.T) {
	passwords := map[string]string{}
	for component := range componentTables {
		passwords[component] = strings.ReplaceAll(component, "-", "_") + strings.Repeat("x", 40)
	}
	if err := ValidateRoleCredentials(passwords); err != nil {
		t.Fatal("component credentials without the optional console", err)
	}
	passwords[FlowConsoleComponent] = "flow_console" + strings.Repeat("x", 40)
	if err := ValidateRoleCredentials(passwords); err != nil {
		t.Fatal("optional console credential rejected", err)
	}
	passwords[FlowConsoleComponent] = passwords["worker"]
	if ValidateRoleCredentials(passwords) == nil {
		t.Fatal("console shares a component credential")
	}
	passwords[FlowConsoleComponent] = "short"
	if ValidateRoleCredentials(passwords) == nil {
		t.Fatal("weak console credential accepted")
	}
	if _, err := ComponentRole(FlowConsoleComponent); err == nil {
		t.Fatal("the observer must never pass as a workflow component")
	}
	delete(passwords, "worker")
	passwords[FlowConsoleComponent] = "flow_console" + strings.Repeat("x", 40)
	if ValidateRoleCredentials(passwords) == nil {
		t.Fatal("console credential replaced a required component credential")
	}
}

func TestDeliveryControllerCredentialIsOptionalDistinctAndRequiresMerge(t *testing.T) {
	passwords := map[string]string{}
	for component := range componentTables {
		passwords[component] = strings.ReplaceAll(component, "-", "_") + strings.Repeat("x", 40)
	}
	passwords[DeliveryControllerComponent] = "delivery_controller" + strings.Repeat("x", 40)
	if err := ValidateRoleCredentials(passwords); err != nil {
		t.Fatal("optional delivery credential rejected", err)
	}
	passwords[FlowConsoleComponent] = "flow_console" + strings.Repeat("x", 40)
	if err := ValidateRoleCredentials(passwords); err != nil {
		t.Fatal("console and delivery credentials together rejected", err)
	}
	passwords[DeliveryControllerComponent] = passwords[FlowConsoleComponent]
	if ValidateRoleCredentials(passwords) == nil {
		t.Fatal("delivery shares the console credential")
	}
	passwords[DeliveryControllerComponent] = "delivery_controller" + strings.Repeat("x", 40)
	if _, err := ComponentRole(DeliveryControllerComponent); err == nil {
		t.Fatal("the delivery controller must never pass as a workflow component")
	}
	delete(passwords, "relay")
	if ValidateRoleCredentials(passwords) == nil {
		t.Fatal("delivery credential replaced a required component credential")
	}
	passwords["relay"] = "relay" + strings.Repeat("x", 40)
	// No pool exists: the merge requirement is refused before any SQL.
	db := &DB{}
	if err := db.ProvisionRolesForVerificationRepair(context.Background(), passwords, "verification", true, true, false, false, false, false, false, false, false, false); err == nil || err.Error() != "delivery requires verified merge capability" {
		t.Fatal("delivery without merge", err)
	}
}
