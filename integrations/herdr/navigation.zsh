[[ -o interactive && -n ${HC_TERMINAL_ID:-} && -z ${TMUX:-}${ZELLIJ:-}${HERDR_PANE_ID:-}${NVIM:-} ]] || return 0
(( $+commands[ax] && $+commands[herdr-app] )) || return 0
[[ "$(ax bindings host)" == herdr-app ]] || return 0

_ax_herdr_move_pane() {
  local result
  result=$(command herdr-app do pane.go --direction "${WIDGET#herdr-pane-}" 2>&1) || zle -M "$result"
}

() {
  local key direction
  for key direction in h left j down k up l right; do
    zle -N "herdr-pane-$direction" _ax_herdr_move_pane
    bindkey "^$key" "herdr-pane-$direction"
  done
}
