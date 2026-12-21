if-shell -F '#{&&:#{!=:#{prefix},C-s},#{==:#{prefix2},None}}' 'set-option -g prefix2 C-s'
bind-key a display-popup -EE -w 90% -h 85% -d "#{pane_current_path}" "exec env AX_ORIGIN_TMUX_PANE=#{pane_id} ax pick"
