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
//
// The rule also takes them out of the shared non-major group: a grouped PR
// with one held module in it does not merge itself at all (see #151).
func TestRenovateDoesNotMergeProtonModulesItself(t *testing.T) {
	raw, err := os.ReadFile("../renovate.json")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		PackageRules []struct {
			MatchPackageNames []string `json:"matchPackageNames"`
			Automerge         *bool    `json:"automerge"`
			// Raw, to tell "groupName": null from no groupName.
			GroupName json.RawMessage `json:"groupName"`
		} `json:"packageRules"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatalf("renovate.json: %v", err)
	}

	const everyProtonModule = "github.com/ProtonMail/**"
	held, ungrouped := false, false
	for _, rule := range config.PackageRules {
		for _, name := range rule.MatchPackageNames {
			every := strings.EqualFold(name, everyProtonModule)
			if !every && !strings.HasPrefix(strings.ToLower(name), "github.com/protonmail/") {
				continue
			}
			if rule.Automerge != nil {
				if every {
					held = !*rule.Automerge
				} else if *rule.Automerge {
					t.Errorf("renovate.json lets Renovate merge its own updates to %s", name)
				}
			}
			if rule.GroupName != nil {
				if every {
					ungrouped = string(rule.GroupName) == "null"
				} else if string(rule.GroupName) != "null" {
					t.Errorf("renovate.json puts %s back in a group: %s", name, rule.GroupName)
				}
			}
		}
	}
	if !held {
		t.Fatalf("renovate.json has no rule with \"automerge\": false for %s", everyProtonModule)
	}
	if !ungrouped {
		t.Errorf("renovate.json has no rule with \"groupName\": null for %s", everyProtonModule)
	}
}
