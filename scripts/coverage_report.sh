#!/usr/bin/env bash
set -euo pipefail
profile="${1:?usage: coverage_report.sh <profile> [summary]}"
out="${2:-coverage-summary.txt}"
go tool cover -func="$profile" > "$out"
total=$(awk '/^total:/{print $3}' "$out")
core=$(awk '$1 ~ /internal\/(contract|pricing|account|engine|store|api|market|broker)\// {pct=$NF; sub(/%/,"",pct); sum+=pct; n++} END {if(n>0) printf "%.2f", sum/n; else print "0.00"}' "$out")
echo "coverage total=${total:-0.0%} core_avg_func=${core}%"
if awk -v c="$core" 'BEGIN{exit !(c<80)}'; then
  echo "::warning title=core coverage below 80%::core average function coverage is ${core}% (<80%)"
fi
