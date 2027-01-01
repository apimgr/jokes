# Contributing

## Local workflow

Use Docker for Go compilation and tests; do not install or run Go directly on the host.

```sh
make build
make lint
make test
PROJECT_TMP_DIR="${TMPDIR:-$HOME/.local/tmp}/apimgr/jokes"
mkdir -p "$PROJECT_TMP_DIR/runs"
DOCS_TMP="$(mktemp -d "$PROJECT_TMP_DIR/runs/docs-XXXXXX")"
trap 'rm -rf -- "$DOCS_TMP"' EXIT
python3 -m venv "$DOCS_TMP/venv"
"$DOCS_TMP/venv/bin/python" -m pip install -r docs/requirements.txt
"$DOCS_TMP/venv/bin/python" -m mkdocs build --strict --site-dir "$DOCS_TMP/site"
```

Run `./tests/run_tests.sh` for the Docker binary smoke tier. Browser beta checks are run explicitly with `./tests/e2e.sh`.

Fork the repository, create a topic branch in your fork from `main`, and open a pull request to this repository. Include tests for behavior changes and update README, API reference, or operator docs when their descriptions change. Keep changes to AI.md out of feature pull requests; it is the read-only implementation source for this repository.

## Security reports

Do not open a public issue for a vulnerability. Use [GitHub private vulnerability reporting](https://github.com/apimgr/jokes/security/advisories/new). See [the security policy](SECURITY.md) for the disclosure process.
