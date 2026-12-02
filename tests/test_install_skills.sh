#!/usr/bin/env bash
# test_install_skills.sh - verify install-skills.sh against an isolated HOME.
# The real user's home directory is never touched.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALLER="$SCRIPT_DIR/install-skills.sh"
SKILL_SRC="$SCRIPT_DIR/skill/agentlisp"

TMP="$(mktemp -d /tmp/al-skill-test-XXXXXX)"
trap 'rm -rf "$TMP"' EXIT
export HOME="$TMP/home"
export DSH_HOME="$TMP/dsh-home"
mkdir -p "$HOME" "$DSH_HOME"

fail() { echo "FAIL: $1" >&2; exit 1; }
note() { echo "== $1"; }

HARNESS_DIRS=(
  "$HOME/.agents/skills"
  "$HOME/.claude/skills"
  "$HOME/.codex/skills"
  "$HOME/.gemini/config/skills"
  "$HOME/.omp/agent/skills"
  "$HOME/.pi/agent/skills"
  "$HOME/.config/opencode/skills"
  "$HOME/.cursor/skills"
  "$HOME/.codeium/windsurf/skills"
  "$DSH_HOME/skills"
)

# 1. --dry-run makes zero filesystem changes.
note "dry-run leaves the filesystem untouched"
before="$(find "$HOME" "$DSH_HOME" | sort)"
"$INSTALLER" --all --dry-run >/dev/null
after="$(find "$HOME" "$DSH_HOME" | sort)"
[[ "$before" == "$after" ]] || fail "dry-run changed the filesystem"
echo "   ok: no changes"

# 2. Default run installs only always-on and locally detected directories.
#    A restricted PATH makes command-based detection deterministic; the DSH
#    home exists, so exactly Shared + DeepSeek Harness must be installed.
note "default install covers shared and locally detected directories only"
out="$(PATH=/usr/bin:/bin "$INSTALLER")"
[[ -L "$HOME/.agents/skills/agentlisp" ]] || fail "shared symlink missing"
[[ "$(readlink -f "$HOME/.agents/skills/agentlisp")" == "$SKILL_SRC" ]] || fail "shared symlink target wrong"
[[ -L "$DSH_HOME/skills/agentlisp" ]] || fail "existing DSH home was not detected"
[[ ! -e "$HOME/.claude/skills" ]] || fail "undetected harness was installed anyway"
echo "   ok: shared + DSH only"

# 3. --all --symlink creates valid symlinks; SKILL.md readable through each.
note "symlink install for all ten harnesses"
"$INSTALLER" --all --symlink >/dev/null
for dir in "${HARNESS_DIRS[@]}"; do
  dest="$dir/agentlisp"
  [[ -L "$dest" ]] || fail "$dest is not a symlink"
  [[ "$(readlink -f "$dest")" == "$SKILL_SRC" ]] || fail "$dest points elsewhere"
  grep -q "^name: agentlisp\$" "$dest/SKILL.md" || fail "SKILL.md unreadable through $dest"
done
echo "   ok: 10/10 symlinks readable"

# 4. Foreign data is never replaced.
note "foreign directories and symlinks are preserved"
foreign="$HOME/.claude/skills/agentlisp"
rm "$foreign"
mkdir -p "$foreign"
echo "keep me" > "$foreign/precious.txt"
mkdir -p "$HOME/.cursor/skills"
echo "not ours" > "$HOME/.cursor/skills/not-ours"
rm "$HOME/.pi/agent/skills/agentlisp"   # free the slot; ln -s never dereferences it
mkdir -p "$TMP/elsewhere"
ln -sfn "$TMP/elsewhere" "$HOME/.pi/agent/skills/agentlisp"
out="$("$INSTALLER" --all --symlink 2>/dev/null)"
grep -q "Done (8 target(s))." <<<"$out" || fail "expected Done (8 target(s)), got: $out"
[[ "$(cat "$foreign/precious.txt")" == "keep me" ]] || fail "foreign directory was replaced"
[[ -f "$HOME/.cursor/skills/not-ours" ]] || fail "foreign file removed"
[[ "$(readlink "$HOME/.pi/agent/skills/agentlisp")" == "$TMP/elsewhere" ]] || fail "foreign symlink replaced"
echo "   ok: foreign entries untouched (8/10 installed)"

# 5. --copy installs real directory copies; foreign slots stay untouched.
note "copy mode replaces our installs with real copies"
out="$("$INSTALLER" --all --copy 2>/dev/null)"
grep -q "Done (8 target(s))." <<<"$out" || fail "copy mode count wrong: $out"
for dir in "${HARNESS_DIRS[@]}"; do
  dest="$dir/agentlisp"
  if [[ "$dir" == "$HOME/.claude/skills" ]]; then
    [[ -f "$dest/precious.txt" ]] || fail "foreign directory replaced at $dest"
    continue
  fi
  if [[ "$dir" == "$HOME/.pi/agent/skills" ]]; then
    [[ -L "$dest" && "$(readlink "$dest")" == "$TMP/elsewhere" ]] || fail "foreign symlink replaced at $dest"
    continue
  fi
  [[ -d "$dest" && ! -L "$dest" ]] || fail "$dest is not a directory copy"
  grep -q "^name: agentlisp\$" "$dest/SKILL.md" || fail "copy SKILL.md unreadable at $dest"
done
echo "   ok: 8/10 copies readable, foreign slots intact"

# 6. --uninstall removes only our copies and is idempotent.
note "uninstall removes ours, preserves foreign, is idempotent"
"$INSTALLER" --all --uninstall >/dev/null
for dir in "${HARNESS_DIRS[@]}"; do
  dest="$dir/agentlisp"
  if [[ "$dir" == "$HOME/.claude/skills" ]]; then
    [[ -f "$dest/precious.txt" ]] || fail "foreign directory removed at $dest"
    continue
  fi
  if [[ "$dir" == "$HOME/.pi/agent/skills" ]]; then
    [[ -L "$dest" && "$(readlink "$dest")" == "$TMP/elsewhere" ]] || fail "foreign symlink removed at $dest"
    continue
  fi
  [[ ! -e "$dest" ]] || fail "our copy at $dest was not removed"
done
"$INSTALLER" --all --uninstall >/dev/null   # idempotent second run
echo "   ok: clean and idempotent"

# 7. Trailing notes appear only when binary/ASDF links are missing.
#    Isolate PATH so this test stays valid even after `make install-all`.
note "post-install guidance notes"
out="$(PATH=/usr/bin:/bin "$INSTALLER" 2>/dev/null)"
grep -q "agentlisp' binary is not on PATH" <<<"$out" || fail "PATH note missing"
grep -q "make install-lisp" <<<"$out" || fail "ASDF note missing"

mkdir -p "$TMP/bin" "$HOME/.local/share/common-lisp/source"
printf '#!/bin/sh\nexit 0\n' > "$TMP/bin/agentlisp"
chmod +x "$TMP/bin/agentlisp"
ln -sfnT "$SCRIPT_DIR" "$HOME/.local/share/common-lisp/source/agentlisp"
out="$(PATH="$TMP/bin:/usr/bin:/bin" "$INSTALLER" 2>/dev/null)"
if grep -q "binary is not on PATH" <<<"$out"; then fail "unexpected PATH note when binary is present"; fi
if grep -q "make install-lisp" <<<"$out"; then fail "unexpected ASDF note when symlink is present"; fi
echo "   ok: guidance shown/suppressed accurately"

echo "test_install_skills: all checks passed"
