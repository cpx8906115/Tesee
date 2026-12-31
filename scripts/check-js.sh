#!/bin/sh
# JS syntax check (E3): node --check over every shipped
# frontend script (~10.5k lines with no build step, so a
# syntax error otherwise ships silently and breaks the page
# in the Feiniu WKWebView) plus inline <script> blocks in the
# HTML shells. Template placeholders in shell.html are inside
# strings/attributes, not JS, except the theme bootstrap
# which is plain JS.
set -eu
cd "$(dirname "$0")/.."
fail=0
for f in internal/web/static/*.js internal/mediaweb/static/*.js; do
  if ! node --check "$f"; then
    echo "check-js: FAIL $f" >&2
    fail=1
  fi
done
# Inline scripts: extract src-less <script> bodies to temp
# files and check them too.
python3 - <<'PY' || fail=1
import re, subprocess, sys, tempfile, os
htmls = ["internal/mediaweb/static/index.html",
         "internal/mediaweb/static/music.html",
         "internal/web/templates/shell.html"]
bad = 0
for h in htmls:
    src = open(h, encoding="utf-8").read()
    for i, m in enumerate(re.finditer(r"<script(?![^>]*\bsrc=)[^>]*>(.*?)</script>", src, re.S)):
        body = m.group(1).strip()
        if not body:
            continue
        with tempfile.NamedTemporaryFile("w", suffix=".js", delete=False) as t:
            t.write(body)
            path = t.name
        r = subprocess.run(["node", "--check", path],
                           capture_output=True, text=True)
        os.unlink(path)
        if r.returncode != 0:
            print(f"check-js: FAIL {h} inline script #{i}\n{r.stderr}", file=sys.stderr)
            bad = 1
sys.exit(bad)
PY
if [ "$fail" != "0" ]; then
  exit 1
fi
echo "check-js: all frontend scripts OK"
