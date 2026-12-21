if-shell -F '#{&&:#{!=:#{prefix},C-s},#{==:#{prefix2},None}}' 'set-option -g prefix2 C-s'
bind-key a display-popup -EE -w 90% -h 85% -d "#{pane_current_path}" "exec env AX_ORIGIN_TMUX_PANE=#{pane_id} ax pick"
bind-key y run-shell -b 'if id=$(AX_ORIGIN_TMUX_PANE=#{pane_id} ax current --last --yank); then tmux display-message -t "#{pane_id}" -l "Copied $id"; else tmux display-message -t "#{pane_id}" "No origin or recent Session"; fi'
