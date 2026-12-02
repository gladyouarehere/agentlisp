#!/usr/bin/env bash
set -euo pipefail

# install-skills.sh - Install the agentlisp skill for all detected AI harnesses.
#
# Supported harnesses:
#   - Universal / Shared (~/.agents/skills)
#   - Claude Code        (~/.claude/skills)
#   - Codex              (~/.codex/skills)
#   - Antigravity        (~/.gemini/config/skills)
#   - Oh My Pi           (~/.omp/agent/skills)
#   - Pi                 (~/.pi/agent/skills)
#   - OpenCode           (~/.config/opencode/skills)
#   - Cursor             (~/.cursor/skills)
#   - Windsurf           (~/.codeium/windsurf/skills)
#   - DeepSeek Harness   ($DSH_HOME/skills or ~/.dsh/skills)
#
# Removal is guarded: only symlinks pointing at this checkout or copies whose
# SKILL.md declares "name: agentlisp" are ever replaced or uninstalled.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SKILL_NAME="agentlisp"
SKILL_SRC="$SCRIPT_DIR/skill/$SKILL_NAME"

MODE="symlink"
INSTALL_ALL=false
UNINSTALL=false
DRY_RUN=false

usage() {
  cat <<EOF
Usage: $(basename "$0") [options]

Install the '$SKILL_NAME' skill into all detected AI coding harnesses on this machine.

Options:
  --symlink      Install via symlinks to $SKILL_SRC (default)
  --copy         Copy skill files instead of symlinking
  --all          Install for all known harnesses, even if not detected
  --uninstall    Remove installed '$SKILL_NAME' skills from all harness directories
  --dry-run      Show what would be done without making changes
  -h, --help     Show this help message
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --symlink)   MODE="symlink" ;;
    --copy)      MODE="copy" ;;
    --all)       INSTALL_ALL=true ;;
    --uninstall) UNINSTALL=true ;;
    --dry-run)   DRY_RUN=true ;;
    -h|--help)   usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage >&2; exit 1 ;;
  esac
  shift
done

if [[ "$UNINSTALL" == false && ! -f "$SKILL_SRC/SKILL.md" ]]; then
  echo "Error: skill source not found at $SKILL_SRC/SKILL.md" >&2
  exit 1
fi

has_cmd() { command -v "$1" >/dev/null 2>&1; }

# ours <dest>: true when dest is our symlink or one of our copies.
ours() {
  local dest="$1"
  if [[ -L "$dest" ]]; then
    local dest_real src_real
    dest_real="$(readlink -m "$dest" 2>/dev/null || true)"
    src_real="$(readlink -m "$SKILL_SRC" 2>/dev/null || true)"
    [[ -n "$src_real" && "$dest_real" == "$src_real" ]]
    return
  fi
  [[ -d "$dest" && -f "$dest/SKILL.md" ]] && grep -q "^name: $SKILL_NAME\$" "$dest/SKILL.md"
}

install_target() {
  local label="$1"
  local skills_dir="$2"
  local dest="$skills_dir/$SKILL_NAME"

  if [[ "$UNINSTALL" == true ]]; then
    if [[ -L "$dest" || -e "$dest" ]]; then
      if ! ours "$dest"; then
        echo "skip     $label: $dest exists and is not a $SKILL_NAME install" >&2
        return 1
      fi
      if [[ "$DRY_RUN" == true ]]; then
        echo "[dry-run] remove  $label -> $dest"
      else
        rm -rf "$dest"
        echo "removed  $label -> $dest"
      fi
      return 0
    fi
    return 1
  fi

  if [[ -L "$dest" || -e "$dest" ]] && ! ours "$dest"; then
    echo "skip     $label: $dest exists and is not a $SKILL_NAME install" >&2
    return 1
  fi
  if [[ "$DRY_RUN" == true ]]; then
    echo "[dry-run] install $label ($MODE) -> $dest"
    return 0
  fi

  mkdir -p "$skills_dir"
  rm -rf "$dest"
  if [[ "$MODE" == "symlink" ]]; then
    ln -s "$SKILL_SRC" "$dest"
  else
    cp -R "$SKILL_SRC" "$dest"
  fi
  echo "installed $label ($MODE) -> $dest"
  return 0
}

check_and_run() {
  local label="$1"
  local skills_dir="$2"
  local detected="$3"
  if [[ "$UNINSTALL" == true || "$INSTALL_ALL" == true || "$detected" == true ]]; then
    install_target "$label" "$skills_dir"
    return $?
  fi
  return 1
}

INSTALLED_COUNT=0

# 1. Universal cross-agent skills directory (~/.agents/skills)
if check_and_run "Shared (~/.agents)" "$HOME/.agents/skills" true; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 2. Claude Code
detected=false
if has_cmd claude || [[ -d "$HOME/.claude" ]]; then detected=true; fi
if check_and_run "Claude Code" "$HOME/.claude/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 3. Codex
detected=false
if has_cmd codex || [[ -d "$HOME/.codex" ]]; then detected=true; fi
if check_and_run "Codex" "$HOME/.codex/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 4. Antigravity
detected=false
if has_cmd agy || has_cmd antigravity || [[ -d "$HOME/.gemini/config" ]] || [[ -d "$HOME/.gemini/antigravity-cli" ]]; then
  detected=true
fi
if check_and_run "Antigravity" "$HOME/.gemini/config/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 5. Oh My Pi (omp)
detected=false
if has_cmd omp || [[ -d "$HOME/.omp" ]]; then detected=true; fi
if check_and_run "Oh My Pi" "$HOME/.omp/agent/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 6. Pi
detected=false
if has_cmd pi || [[ -d "$HOME/.pi" ]]; then detected=true; fi
if check_and_run "Pi" "$HOME/.pi/agent/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 7. OpenCode
detected=false
if has_cmd opencode || [[ -d "$HOME/.config/opencode" ]] || [[ -d "$HOME/.opencode" ]]; then
  detected=true
fi
if check_and_run "OpenCode" "$HOME/.config/opencode/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 8. Cursor (optional if present)
detected=false
if has_cmd cursor || [[ -d "$HOME/.cursor" ]]; then detected=true; fi
if check_and_run "Cursor" "$HOME/.cursor/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 9. Windsurf (optional if present)
detected=false
if has_cmd windsurf || [[ -d "$HOME/.codeium/windsurf" ]]; then detected=true; fi
if check_and_run "Windsurf" "$HOME/.codeium/windsurf/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

# 10. DeepSeek Harness (dsh)
dsh_home=${DSH_HOME-}
if [[ "$dsh_home" != *[![:space:]]* ]]; then dsh_home="$HOME/.dsh"; fi
case "$dsh_home" in
  '~') dsh_home="$HOME" ;;
  '~/'*|'~\'*) dsh_home="$HOME/${dsh_home:2}" ;;
esac
detected=false
if has_cmd dsh || [[ -d "$dsh_home" ]]; then detected=true; fi
if check_and_run "DeepSeek Harness" "$dsh_home/skills" "$detected"; then
  INSTALLED_COUNT=$((INSTALLED_COUNT + 1))
fi

if [[ "$UNINSTALL" == false ]]; then
  echo ""
  echo "Done ($INSTALLED_COUNT target(s))."
  if ! has_cmd agentlisp; then
    echo "Note: 'agentlisp' binary is not on PATH yet. Run 'make install' to install it to ~/.local/bin/agentlisp."
  fi
  if [[ ! -e "$HOME/.local/share/common-lisp/source/agentlisp" ]]; then
    echo "Note: ASDF source not linked yet. Run 'make install-lisp' so (asdf:load-system :agentlisp) works globally."
  fi
fi
