#!/usr/bin/env bash
# Mutation testing of the decision logic in protonsdk, with the gremlins
# version go.mod pins (vendored, like staticcheck). Works offline.
#
#   scripts/mutation.sh              all targets
#   scripts/mutation.sh ical.go      one target
#
# Each target is mutated on its own and only the tests that reach it run, to
# keep the whole run under about 15 minutes. gremlins mutates conditions,
# comparison boundaries, arithmetic, increments and signs, runs the tests per
# mutant and calls a mutant killed when they fail.
#
# gremlins' exit status is not the gate: its efficacy figure leaves out timed
# out mutants, and it fails a run that kills exactly the threshold. The script
# reads gremlins' JSON output instead and fails a target when
#   - any mutant timed out (its fate is unknown), or
#   - fewer than THRESHOLD percent of the mutants the tests reach, that is
#     killed / (killed + lived), are killed. Exactly THRESHOLD passes.
# It also fails when gremlins itself fails (for example on a build error).
set -euo pipefail

cd "$(dirname "$0")/.."

export GOFLAGS="${GOFLAGS:--mod=vendor}"
export GOPROXY="${GOPROXY:-off}"

THRESHOLD=85
# A mutant is stopped after this many times the length of the coverage run.
# The coverage run of a few fast tests lasts well under a second, so the
# factor is high enough for go to build the mutated package.
TIMEOUT_COEFFICIENT=100
# One worker: with two, the builds of the mutants compete for the CPU and some
# run into the timeout, which leaves them unverified.
WORKERS=1

command -v jq >/dev/null || { echo "mutation.sh needs jq" >&2; exit 2; }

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

# Last run (gremlins v0.6.0): every mutant the tests reach was
# killed in all three files, so none had to be written off as equivalent.
# gremlins reported four mutants as not covered and does not count them:
# ical.go:22 (the maxEventBytes constant), ical.go:114 and 116 (case clauses
# of parseVEvent) and sendprefs.go:348 (a case clause of setMIMEPreferences).
# If a survivor is ever written off, list it here by file and line with the
# reason.

if (($# > 1)); then
  echo "usage: scripts/mutation.sh [file.go]" >&2
  exit 2
fi
only="${1:-}"
if (($# == 1)); then
  known=()
  for target in "${TARGETS[@]}"; do
    known+=("${target%%|*}")
  done
  found=0
  for file in "${known[@]}"; do
    [[ "$file" == "$only" ]] && found=1
  done
  if ((!found)); then
    echo "unknown target '$only'; targets: ${known[*]}" >&2
    exit 2
  fi
fi

out=""
trap '[[ -z "$out" ]] || rm -f "$out"' EXIT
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
  out="$(mktemp)"
  if ! GOFLAGS="$GOFLAGS -count=1 -run=$tests" go run github.com/go-gremlins/gremlins/cmd/gremlins unleash \
    --workers "$WORKERS" \
    --timeout-coefficient "$TIMEOUT_COEFFICIENT" \
    --output "$out" \
    "${exclude[@]}" ./protonsdk; then
    echo "FAIL: gremlins failed on $file" >&2
    status=1
    rm -f "$out"
    continue
  fi

  # Count by status over the mutants gremlins listed for this file.
  count() { jq --arg s "$1" '[.files[].mutations[] | select(.status == $s)] | length' "$out"; }
  killed="$(count KILLED)"
  lived="$(count LIVED)"
  timedout="$(count 'TIMED OUT')"
  notcovered="$(count 'NOT COVERED')"
  reached=$((killed + lived))
  echo "$file: killed $killed, lived $lived, timed out $timedout, not covered $notcovered (threshold ${THRESHOLD}%)"
  if ((lived > 0)); then
    jq -r '.files[].mutations[] | select(.status == "LIVED") | "  lived: \(.type) at line \(.line)"' "$out"
  fi
  if ((timedout > 0)); then
    jq -r '.files[].mutations[] | select(.status == "TIMED OUT") | "  timed out: \(.type) at line \(.line)"' "$out"
    echo "FAIL: $file has $timedout timed out mutants" >&2
    status=1
  fi
  if ((reached == 0 || killed * 100 < THRESHOLD * reached)); then
    echo "FAIL: $file kills $killed of $reached reachable mutants, below ${THRESHOLD}%" >&2
    status=1
  fi
  rm -f "$out"
done
exit "$status"
