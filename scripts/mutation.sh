#!/usr/bin/env bash
# Mutation testing of the decision logic in protonsdk, with the gremlins
# version go.mod pins (vendored, like staticcheck). Works offline.
#
#   scripts/mutation.sh              all targets
#   scripts/mutation.sh ical.go      one target
#
# Each target is mutated on its own and only the tests that reach it run, to
# keep the whole run under about 15 minutes on two cores. gremlins mutates
# conditions, comparison boundaries, arithmetic, increments and signs, runs
# the tests per mutant and calls a mutant killed when they fail. A target
# fails when fewer than THRESHOLD percent of the mutants the tests reach are
# killed.
set -euo pipefail

cd "$(dirname "$0")/.."

export GOFLAGS="${GOFLAGS:--mod=vendor}"
export GOPROXY="${GOPROXY:-off}"

THRESHOLD=85
# A mutant is stopped after this many times the length of the coverage run.
# The coverage run of a few fast tests lasts well under a second, so the
# factor is high enough for go to build the mutated package.
TIMEOUT_COEFFICIENT=100
WORKERS=2

# file | tests (a go test -run regexp) | what it decides
TARGETS=(
  # joinParts (a signed property is not replaced by an unsigned one) and
  # openCalendarEvent.
  'ical.go|Calendar|Invitee'
  # sendPrefsBuilder: whether to encrypt and sign.
  'sendprefs.go|BuildSendPrefs|SendPreferences|SendPrefs'
  # signatureCheck, verifyText and canonicalAddress.
  'signature.go|SignatureCheck|VerifyText|CanonicalAddress|TrimLineEnds|ContactsSyncVerifiesCards|ContactsSyncOpensCards|CalendarSignatures'
)

# Last run (gremlins v0.6.0, two cores): every mutant the tests reach was
# killed in all three files, so none had to be written off as equivalent.
# gremlins reported four mutants as not covered and does not count them:
# ical.go:22 (the maxEventBytes constant), ical.go:114 and 116 (case clauses
# of parseVEvent) and sendprefs.go:348 (a case clause of setMIMEPreferences).
# If a survivor is ever written off, list it here by file and line with the
# reason.

only="${1:-}"
status=0
for target in "${TARGETS[@]}"; do
  file="${target%%|*}"
  tests="${target#*|}"
  if [[ -n "$only" && "$only" != "$file" ]]; then
    continue
  fi

  # gremlins has no include option: leave out every other source file.
  exclude=()
  for other in protonsdk/*.go; do
    other="${other#protonsdk/}"
    case "$other" in
      *_test.go | "$file") ;;
      *) exclude+=(-E "^${other//./\\.}\$") ;;
    esac
  done

  echo "== protonsdk/$file (tests: $tests)"
  GOFLAGS="$GOFLAGS -count=1 -run=$tests" go run github.com/go-gremlins/gremlins/cmd/gremlins unleash \
    --workers "$WORKERS" \
    --timeout-coefficient "$TIMEOUT_COEFFICIENT" \
    --threshold-efficacy "$THRESHOLD" \
    "${exclude[@]}" ./protonsdk || status=1
done
exit "$status"
