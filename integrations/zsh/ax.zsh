# Source after setting PATH and defining your own aliases and functions.
[[ -o interactive ]] || return 0

() {
  emulate -L zsh
  if [[ $(command 'ax' help) != *'  ax --wrap '* ]]; then
    print -u2 'ax.zsh: need ax with --wrap on PATH; no functions added'
    return 1
  fi
  local name
  for name in 'claude' 'codex' 'omp' 'pi' 'agy' 'grok' 'opencode'; do
    (( ${+aliases[$name]} || ${+galiases[$name]} || ${+functions[$name]} )) && continue
    # Only the fixed name is interpolated here. Arguments stay an array at call time.
    functions[$name]="command 'ax' '--wrap' '$name' \"\$@\""
  done

  # Opt-in cooperative idle-prompt handoff for AgentSwitch split popups.
  [[ ${AX_SPLIT_HANDOFF:-1} == '0' ]] && return 0
  [[ -o zle && -t 0 && -t 1 ]] || return 0
  if [[ -n ${ZELLIJ_PANE_ID:-} || -n ${HERDR_SOCKET_PATH:-} || -n ${HC_TERMINAL_ID:-} ]]; then
    return 0
  elif [[ -n ${TMUX:-} && -n ${TMUX_PANE:-} ]]; then
    :
  elif [[ ${TERM_PROGRAM:-} == 'rex' && -n ${REX_BLOCK:-} ]]; then
    :
  elif [[ ${TERM_PROGRAM:-} == 'tern' && -n ${TERN_PANE:-} && -n ${TERN_PANE_SOCKET:-} ]]; then
    :
  else
    return 0
  fi

  zmodload zsh/zle zsh/net/socket zsh/parameter zsh/system 2>/dev/null || return 0
  zmodload -F zsh/files b:zf_rm b:zf_chmod 2>/dev/null || return 0
  autoload -Uz add-zsh-hook add-zle-hook-widget 2>/dev/null || return 0

  local bin=${commands[ax]:-}
  [[ $bin == /* && -x $bin ]] || return 0
  local dir
  dir=$(command "$bin" '__ax_handoff_dir' 2>/dev/null) || return 0
  [[ $dir == /tmp/ax-sh-* && $dir != *$'\n'* ]] || return 0

  if (( ${+functions[_ax_sh_close]} )); then
    _ax_sh_close
  fi
  typeset -g _ax_sh_bin=$bin
  typeset -g _ax_sh_dir=$dir
  typeset -g _ax_sh_sock="${dir}/${sysparams[pid]}.sock"
  typeset -g _ax_sh_fd=''
  typeset -g _ax_sh_isearch=''
  typeset -ga _ax_sh_lines=()

  _ax_sh_close_fd() {
    emulate -L zsh
    local fd=$1
    # Scope stderr redirection so bare exec never redirects the shell's fd 2.
    [[ $fd == <-> ]] && { exec {fd}>&-; } 2>/dev/null
  }

  _ax_sh_close() {
    emulate -L zsh
    [[ $$ == $sysparams[pid] ]] || return 0
    if [[ -n ${_ax_sh_fd:-} ]]; then
      zle -F "$_ax_sh_fd" 2>/dev/null
      _ax_sh_close_fd "$_ax_sh_fd"
      _ax_sh_fd=''
    fi
    [[ -n ${_ax_sh_sock:-} ]] && zf_rm -f -- "$_ax_sh_sock" 2>/dev/null
  }

  _ax_sh_open() {
    emulate -L zsh
    [[ $$ == $sysparams[pid] ]] || return 0
    _ax_sh_isearch=''
    [[ -n ${_ax_sh_fd:-} || -z ${_ax_sh_sock:-} ]] && return 0
    zf_rm -f -- "$_ax_sh_sock" 2>/dev/null
    if zsocket -l -- "$_ax_sh_sock" 2>/dev/null; then
      _ax_sh_fd=$REPLY
      zf_chmod 0600 -- "$_ax_sh_sock" 2>/dev/null
      zle -F -w "$_ax_sh_fd" _ax_sh_on_socket
    fi
  }

  _ax_sh_isearch_on() {
    emulate -L zsh
    _ax_sh_isearch=1
  }

  _ax_sh_isearch_off() {
    emulate -L zsh
    _ax_sh_isearch=''
  }

  _ax_sh_origin_matches() {
    emulate -L zsh
    local req_mux=$1 req_server=$2 req_win=$3 req_origin=$4
    if [[ -n ${ZELLIJ_PANE_ID:-} || -n ${HERDR_SOCKET_PATH:-} || -n ${HC_TERMINAL_ID:-} ]]; then
      return 1
    elif [[ -n ${TMUX:-} && -n ${TMUX_PANE:-} ]]; then
      [[ $req_mux == 'tmux' && -z $req_win && $req_origin == $TMUX_PANE && $req_server == ${TMUX%,*} ]]
    elif [[ ${TERM_PROGRAM:-} == 'rex' && -n ${REX_BLOCK:-} ]]; then
      [[ $req_mux == 'rex' && -z $req_win && $req_origin == $REX_BLOCK ]] &&
        [[ -z ${REX_SERVER:-} || $REX_SERVER == $req_server ]]
    elif [[ ${TERM_PROGRAM:-} == 'tern' && -n ${TERN_PANE:-} && -n ${TERN_PANE_SOCKET:-} ]]; then
      [[ $req_mux == 'tern' && $req_origin == $TERN_PANE && $req_server == $TERN_PANE_SOCKET && $req_win == ${TERN_WINDOW_KEY:-} ]]
    else
      return 1
    fi
  }

  _ax_sh_idle() {
    emulate -L zsh
    [[ -z $BUFFER && -z $PREBUFFER && $CONTEXT == 'start' && -z ${_ax_sh_isearch:-} ]] &&
      [[ $KEYMAP == 'main' || $KEYMAP == 'emacs' || $KEYMAP == 'viins' || $KEYMAP == 'vicmd' ]] &&
      (( ${#jobstates} == 0 && PENDING == 0 && ZLE_RECURSIVE == 0 && ${REGION_ACTIVE:-0} == 0 ))
  }

  # Read one strictly byte- and time-bounded newline-framed message into
  # _ax_sh_lines, preserving empty lines and rejecting NULs or trailing data.
  _ax_sh_read_frame() {
    emulate -L zsh
    local fd=$1 max_bytes=$2 want_lines=$3 timeout=$4
    local buf='' chunk='' nl=$'\n' reads=0 rem=0 stripped=''
    _ax_sh_lines=()
    while (( reads < 8 )); do
      (( reads++ ))
      rem=$(( max_bytes - ${#buf} ))
      (( rem <= 0 )) && return 1
      sysread -s "$rem" -t "$timeout" -i "$fd" chunk 2>/dev/null || return 1
      [[ $chunk == *$'\0'* ]] && return 1
      buf+=$chunk
      stripped=${buf//[^$nl]/}
      if (( ${#stripped} > want_lines )); then
        return 1
      fi
      if (( ${#stripped} == want_lines )); then
        [[ ${buf[-1]} == $nl ]] || return 1
        local rest=$buf
        while [[ $rest == *$nl* ]]; do
          _ax_sh_lines+=( "${rest%%$nl*}" )
          rest=${rest#*$nl}
        done
        [[ -z $rest && ${#_ax_sh_lines} == $want_lines ]] && return 0
        return 1
      fi
    done
    return 1
  }

  _ax_sh_valid_id() {
    emulate -L zsh
    local val=$1
    (( ${#val} >= 1 && ${#val} <= 128 )) &&
      [[ $val != '.' && $val != '..' && $val != -* && $val != *[/\\[:cntrl:]]* ]]
  }

  _ax_sh_valid_host() {
    emulate -L zsh
    local val=$1
    (( ${#val} >= 1 && ${#val} <= 128 )) &&
      [[ $val != '.' && $val != '..' && $val != -* && $val != *[/\\[:space:][:cntrl:]]* ]]
  }

  _ax_sh_valid_hex() {
    emulate -L zsh
    local val=$1 want_len=$2
    (( ${#val} == want_len )) && [[ $val != *[^0-9a-f]* ]]
  }

  # Phase 2 reads either a single-line ABORT or one of the fixed AX actions
  # (3-line VIEW for PROBE; 6-line PEER_VIEW or 5-line PEER_ATTACH for
  # PROBE_PEER), strictly bounded in bytes and time.
  _ax_sh_read_commit() {
    emulate -L zsh
    local fd=$1 probe_op=$2
    local buf='' chunk='' nl=$'\n' reads=0 rem=0 stripped='' op='' want=0 max_bytes=512
    _ax_sh_lines=()
    while (( reads < 8 )); do
      (( reads++ ))
      rem=$(( max_bytes - ${#buf} ))
      (( rem <= 0 )) && return 1
      sysread -s "$rem" -t 2 -i "$fd" chunk 2>/dev/null || return 1
      [[ $chunk == *$'\0'* ]] && return 1
      buf+=$chunk
      stripped=${buf//[^$nl]/}
      if (( ${#stripped} >= 1 )) && [[ -z $op ]]; then
        op=${buf%%$nl*}
        if [[ $probe_op == 'PROBE' ]]; then
          [[ $op == 'VIEW' ]] || return 1
          want=3; max_bytes=256
        elif [[ $probe_op == 'PROBE_PEER' ]]; then
          case $op in
            PEER_VIEW) want=6; max_bytes=512 ;;
            PEER_ATTACH) want=5; max_bytes=512 ;;
            *) return 1 ;;
          esac
        else
          return 1
        fi
        (( ${#buf} > max_bytes )) && return 1
      fi
      if (( want > 0 && ${#stripped} > want )); then
        return 1
      fi
      if (( want > 0 && ${#stripped} == want )); then
        [[ ${buf[-1]} == $nl ]] || return 1
        local rest=$buf
        while [[ $rest == *$nl* ]]; do
          _ax_sh_lines+=( "${rest%%$nl*}" )
          rest=${rest#*$nl}
        done
        [[ -z $rest && ${#_ax_sh_lines} == $want && ${_ax_sh_lines[1]} == $op ]] && return 0
        return 1
      fi
    done
    return 1
  }

  _ax_sh_on_socket() {
    emulate -L zsh
    [[ $$ == $sysparams[pid] ]] || return 0
    if [[ -n ${2:-} ]]; then
      _ax_sh_close
      return 0
    fi
    local lfd=$1 cfd=''
    zsocket -a "$lfd" 2>/dev/null || return 0
    cfd=$REPLY

    if ! _ax_sh_read_frame "$cfd" 1024 8 1; then
      _ax_sh_close_fd "$cfd"
      return 0
    fi

    local proto=${_ax_sh_lines[1]} op=${_ax_sh_lines[2]} req_mux=${_ax_sh_lines[3]}
    local req_server=${_ax_sh_lines[4]} req_win=${_ax_sh_lines[5]} req_origin=${_ax_sh_lines[6]}
    local req_uid=${_ax_sh_lines[7]} req_pid=${_ax_sh_lines[8]}

    if [[ $proto != 'AX-SPLIT-HANDOFF-1' || ($op != 'PROBE' && $op != 'PROBE_PEER') ]]; then
      print -u "$cfd" -- 'REJECT' 2>/dev/null
      _ax_sh_close_fd "$cfd"
      return 0
    fi

    if [[ $req_uid != $EUID || $req_pid != $sysparams[pid] ]] ||
       ! _ax_sh_origin_matches "$req_mux" "$req_server" "$req_win" "$req_origin"; then
      if [[ $op == 'PROBE_PEER' ]]; then
        print -u "$cfd" -- 'REJECT_ORIGIN' 2>/dev/null
      else
        print -u "$cfd" -- 'REJECT' 2>/dev/null
      fi
      _ax_sh_close_fd "$cfd"
      return 0
    fi

    if ! _ax_sh_idle; then
      print -u "$cfd" -- 'BUSY' 2>/dev/null
      _ax_sh_close_fd "$cfd"
      return 0
    fi

    if ! print -u "$cfd" -- 'READY' 2>/dev/null; then
      _ax_sh_close_fd "$cfd"
      return 0
    fi

    if ! _ax_sh_read_commit "$cfd" "$op"; then
      _ax_sh_close_fd "$cfd"
      return 0
    fi
    local action=${_ax_sh_lines[1]}
    local host='' id='' run='' source='' mode='' endpoint=''
    case $action in
      VIEW)
        id=${_ax_sh_lines[2]}
        run=${_ax_sh_lines[3]}
        if ! _ax_sh_valid_id "$id" || ! _ax_sh_valid_hex "$run" 32; then
          print -u "$cfd" -- 'REJECT' 2>/dev/null
          _ax_sh_close_fd "$cfd"
          return 0
        fi
        ;;
      PEER_VIEW)
        host=${_ax_sh_lines[2]}
        id=${_ax_sh_lines[3]}
        run=${_ax_sh_lines[4]}
        source=${_ax_sh_lines[5]}
        endpoint=${_ax_sh_lines[6]}
        if ! _ax_sh_valid_host "$host" || ! _ax_sh_valid_id "$id" ||
           ! _ax_sh_valid_hex "$run" 32 || ! _ax_sh_valid_hex "$source" 64 || ! _ax_sh_valid_hex "$endpoint" 16; then
          print -u "$cfd" -- 'REJECT' 2>/dev/null
          _ax_sh_close_fd "$cfd"
          return 0
        fi
        ;;
      PEER_ATTACH)
        host=${_ax_sh_lines[2]}
        id=${_ax_sh_lines[3]}
        mode=${_ax_sh_lines[4]}
        endpoint=${_ax_sh_lines[5]}
        if ! _ax_sh_valid_host "$host" || ! _ax_sh_valid_id "$id" ||
           [[ $mode != 'clean' && $mode != 'args' ]] || ! _ax_sh_valid_hex "$endpoint" 16; then
          print -u "$cfd" -- 'REJECT' 2>/dev/null
          _ax_sh_close_fd "$cfd"
          return 0
        fi
        ;;
      *)
        print -u "$cfd" -- 'REJECT' 2>/dev/null
        _ax_sh_close_fd "$cfd"
        return 0
        ;;
    esac

    if ! _ax_sh_idle; then
      print -u "$cfd" -- 'BUSY' 2>/dev/null
      _ax_sh_close_fd "$cfd"
      return 0
    fi

    if ! print -u "$cfd" -- 'ACCEPTED' 2>/dev/null; then
      _ax_sh_close_fd "$cfd"
      return 0
    fi
    _ax_sh_close_fd "$cfd"

    _ax_sh_close
    zle -I
    {
      case $action in
        VIEW)
          AX_PENDING_VISIT=$run command "$_ax_sh_bin" '__ax_view' "$id" "$run" </dev/tty >/dev/tty 2>/dev/tty
          ;;
        PEER_VIEW)
          command "$_ax_sh_bin" '__ax_peer_view' "$host" "$id" "$run" "$source" "$endpoint" </dev/tty >/dev/tty 2>/dev/tty
          ;;
        PEER_ATTACH)
          command "$_ax_sh_bin" '__ax_peer_attach' "$host" "$id" "$mode" "$endpoint" </dev/tty >/dev/tty 2>/dev/tty
          ;;
      esac
    } always {
      TRY_BLOCK_ERROR=0
      TRY_BLOCK_INTERRUPT=0
      _ax_sh_open
      zle -R
    }
  }

  zle -N _ax_sh_on_socket
  zle -N _ax_sh_open
  zle -N _ax_sh_close
  zle -N _ax_sh_isearch_on
  zle -N _ax_sh_isearch_off
  add-zsh-hook preexec _ax_sh_close
  add-zsh-hook zshexit _ax_sh_close
  add-zle-hook-widget line-init _ax_sh_open
  add-zle-hook-widget line-finish _ax_sh_close
  add-zle-hook-widget isearch-update _ax_sh_isearch_on
  add-zle-hook-widget isearch-exit _ax_sh_isearch_off
  return 0
}
