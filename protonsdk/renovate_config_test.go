package protonsdk

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Renovate merges its own updates here once the checks are green. For the
// ProtonMail modules (OpenPGP, SRP, the API client, gluon) that is not
// enough: the tests run against an in-process server and passed when the
// -proton builds were swapped for the plain ones. renovate.json therefore
// turns self-merge off for every module under github.com/ProtonMail/, and
// this test keeps that rule in place. Renovate applies the rules in order,
// so a later rule that turns it back on for one of them fails here too.
func TestRenovateDoesNotMergeProtonModulesItself(t *testing.T) {
	raw, err := os.ReadFile("../renovate.json")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		PackageRules []struct {
			MatchPackageNames []string `json:"matchPackageNames"`
			Automerge         *bool    `json:"automerge"`
		} `json:"packageRules"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatalf("renovate.json: %v", err)
	}

	const everyProtonModule = "github.com/ProtonMail/**"
	held := false
	for _, rule := range config.PackageRules {
		if rule.Automerge == nil {
			continue
		}
		for _, name := range rule.MatchPackageNames {
			switch {
			case strings.EqualFold(name, everyProtonModule):
				held = !*rule.Automerge
			case strings.HasPrefix(strings.ToLower(name), "github.com/protonmail/") && *rule.Automerge:
				t.Errorf("renovate.json lets Renovate merge its own updates to %s", name)
			}
		}
	}
	if !held {
		t.Fatalf("renovate.json has no rule with \"automerge\": false for %s", everyProtonModule)
	}
}
