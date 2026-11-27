#!/usr/bin/env sh
# Builds data/corpus.jsonl and data/questions.jsonl (prepare.py) in a
# container, so duckdb needn't be installed. Arguments go to prepare.py, e.g.
# --distractors 2000.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
run=$(command -v podman || command -v docker)
mkdir -p "$here/data"
exec "$run" run --rm -v "$here:/rag:Z" docker.io/library/python:3.12-slim sh -c '
  pip install -q --disable-pip-version-check "duckdb>=1.1" 2>/dev/null
  exec python /rag/prepare.py /rag/data "$@"' prepare "$@"
