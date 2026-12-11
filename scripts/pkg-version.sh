#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 || ! $2 =~ ^(deb|rpm|archlinux)$ ]]; then
  echo 'Usage: pkg-version.sh <semver> <deb|rpm|archlinux>' >&2
  exit 1
fi
version=${1#v}
number='(0|[1-9][0-9]*)'
identifier='[0-9A-Za-z-]+'
if [[ ! $version =~ ^($number)\.($number)\.($number)(-($identifier(\.$identifier)*))?(\+($identifier(\.$identifier)*))?$ ]]; then
  echo "Invalid SemVer: $1" >&2
  exit 1
fi
core=${version%%[-+]*}
rest=${version#"$core"}
pre=''
if [[ $rest == -* ]]; then
  pre=${rest#-}
  pre=${pre%%+*}
  IFS=. read -r -a parts <<< "$pre"
  for part in "${parts[@]}"; do
    if [[ $part =~ ^[0-9]+$ && ${#part} -gt 1 && $part == 0* ]]; then
      echo "Invalid SemVer: $1" >&2
      exit 1
    fi
  done
fi
if [[ -n $pre ]]; then
  if [[ $2 == archlinux ]]; then
    pre=${pre//[.-]/}
    printf '%s%s\n' "$core" "$pre"
  else
    printf '%s~%s\n' "$core" "$pre"
  fi
else
  printf '%s\n' "$core"
fi
