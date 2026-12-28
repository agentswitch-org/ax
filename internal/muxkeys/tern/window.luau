-- AX supplies the launch command and bindings. Tern owns the keymap and UI.
local popupPane = nil
local popupCSSActive = false
local popupModalCSS = [[
.tn-stage > section.tn-pane.pip.pip-focus {
  left: 5% !important;
  top: 6% !important;
  right: 5% !important;
  bottom: 6% !important;
  width: 90% !important;
  height: 88% !important;
  max-width: none !important;
  max-height: none !important;
  transform: none !important;
  border-radius: 16px !important;
  box-shadow: var(--modal-shadow) !important;
  z-index: 900 !important;
}
.tn-stage > section.tn-pane.pip.pip-focus > .tn-head {
  display: none !important;
}
.tn-stage > section.tn-pane:not(.pip-focus) {
  opacity: 0.45 !important;
  filter: blur(1.5px) !important;
}
]]
local function setPopupCSS(on)
    if popupCSSActive == on then return end
    popupCSSActive = on
    tern.css("ax_popup", on and popupModalCSS or "")
end
local function launch(cx, verb)
    if cx.hosts:current().kind ~= "local" then
        cx:toast("warning", "Open AgentSwitch on the local host")
        return
    end
    local origin = cx.session:focused()
    if not origin then return end
    if popupPane then
        local existing = cx.session:pane(popupPane)
        if existing then
            setPopupCSS(true)
            cx.layout:focus(popupPane)
            return
        end
        popupPane = nil
        setPopupCSS(false)
    end
    local info = cx.session:pane(origin)
    local spec = {
        cwd = info and info.cwd ~= "" and info.cwd or nil,
        command = "exec env AX_ORIGIN_TERN_PANE=" .. string.format("%.0f", origin) .. " " .. config.command .. " " .. verb,
    }
    local pane = cx.layout:split(origin, "right", spec, { focus = false })
    if pane then
        local ok = cx.layout:float(pane, origin, "tr", { focus = true, size = { 0.9, 0.85 } })
        if ok then
            popupPane = pane
            setPopupCSS(true)
            cx.layout:focus(pane)
            return
        end
        cx.layout:close(pane)
    end
    cx.layout:new_tab(spec)
end

local focusGeneration = 0
local function yank(cx)
    if cx.hosts:current().kind ~= "local" then
        cx:toast("warning", "Copy a Session ID on the local host")
        return
    end
    local origin = cx.session:focused()
    local info = origin and cx.session:pane(origin)
    if not info then return end
    local generation = focusGeneration
    local mode = info.at_prompt and "prompt" or "origin"
    -- A window process gets TERN_WINDOW_KEY, but no terminal block environment.
    local settings = tern.getenv("TERN_CONFIG_DIR") or tern.plugin.dir:match("^(.*)/plugins/agentswitch$")
    local socket = tern.getenv("TERN_DAEMON_SOCKET") or tern.getenv("TERN_PANE_SOCKET")
    if not socket and settings then socket = settings .. "/daemon.sock" end
    local key = tern.getenv("TERN_WINDOW_KEY")
    if not socket or not key then
        cx:toast("error", "Cannot identify the Tern window")
        return
    end
    local env = { AX_TERN_COPY = mode, AX_ORIGIN_TERN_PANE = "", TERN_PANE = string.format("%.0f", origin),
        TERM_PROGRAM = "tern", TERN_WINDOW_KEY = key, TERN_PANE_SOCKET = socket, TMUX = "", TMUX_PANE = "" }
    local argv = { "/bin/sh", "-c", "exec " .. config.command .. " current --json" }
    local started, err = pcall(tern.process.run, argv, { env = env, timeout_ms = 15000 }, function(result, window)
        if result.status ~= 0 then
            window:toast("error", "Cannot copy Session ID", result.stderr)
            return
        end
        local ok, data = pcall(tern.json.decode, result.stdout)
        local now = window.session:pane(origin)
        if generation ~= focusGeneration or window.hosts:current().kind ~= "local" or window.session:focused() ~= origin or not now or now.tab ~= info.tab then
            window:toast("error", "Tern focus changed; copy again")
            return
        end
        if not ok or type(data) ~= "table" or type(data.id) ~= "string" or data.id == "" or
            not ((data.source == "origin" and data.live == true) or
                (data.source == "last_opened" and mode == "prompt" and now.at_prompt)) then
            window:toast("error", "Cannot verify Session ID")
            return
        end
        window:copy(data.id)
        local title = data.name ~= "" and data.name or data.title
        local source = data.source == "origin" and "origin" or "last opened"
        window:toast("success", "Copied " .. data.id, title and title ~= "" and title .. " (" .. source .. ")" or source)
    end)
    if not started then cx:toast("error", "Cannot start AgentSwitch", tostring(err)) end
end

local launchKeys = { pick = {}, new = {}, yank = {} }
local function registerLaunchers()
    tern.command({ id = "pick", title = "AgentSwitch: Switch Session", keys = launchKeys.pick, run = function(cx) launch(cx, "pick") end })
    tern.command({ id = "new", title = "AgentSwitch: New Session", keys = launchKeys.new, run = function(cx) launch(cx, "new") end })
    tern.command({ id = "yank", title = "AgentSwitch: Copy Session ID", keys = launchKeys.yank, run = yank })
end

local editorKeys = { ["C-h"] = "\8", ["C-j"] = "\10", ["C-k"] = "\11", ["C-l"] = "\12", ["C-Left"] = "\27[1;5D", ["C-Right"] = "\27[1;5C" }
local directions = { L = "left", D = "down", U = "up", R = "right" }
local function navigate(cx, key, direction)
    local pane = cx.session:focused()
    local info = pane and cx.session:pane(pane)
    -- Never infer an editor from a tab title, the last command, or a prompt.
    local line = info and info.running and info.running.line
    local program = line and line:match("^%s*(%S+)")
    local base = program and program:match("([^/]+)$")
    if info and not info.at_prompt and (base == "vim" or base == "nvim" or base == "fzf") then
        cx:run(pane, editorKeys[key])
    else
        cx:action("focus_pane:" .. directions[direction])
    end
end

local function cycle(cx, delta)
    local current = cx.sessions:current()
    local ids, at = {}, nil
    for _, session in ipairs(cx.sessions:list()) do
        if session.host == current.host then
            table.insert(ids, session.id)
            if session.id == current.id then at = #ids end
        end
    end
    if at then cx.sessions:switch(ids[(at - 1 + delta) % #ids + 1]) end
end

-- Tern reserves Ctrl-J/K for its editor. Plugin defaults cannot take those
-- chords. Only a deliberate palette command adds a terminal fallback.
local editor = { ["ctrl+j"] = "editor.join_lines", ["ctrl+k"] = "editor.delete_to_line_end" }
local function navigationOverrides(cx, enable)
    local current = cx.settings:keybinds()
    local effective = cx.actions:keys()
    local count = 0
    for chord, first in pairs(editor) do
        local id = "plugin.agentswitch.nav_" .. chord:sub(-1)
        local value = current[chord]
        local actions = effective[chord]
        if enable then
            local source = config.keys[chord]
            if source and (source:match("^navigator ") or source:match("^focus_pane:")) and value == nil and actions and #actions == 1 and actions[1] == first then
                cx.settings:bind(chord, { first, id })
                count += 1
            end
        elseif type(value) == "table" and #value == 2 and value[1] == first and value[2] == id then
            cx.settings:reset(chord)
            count += 1
        end
    end
    -- Tern 1.0.1 drops the plugin layer when settings change. Registering
    -- our command keys again rebuilds it without reloading other plugins.
    if count > 0 then registerLaunchers() end
    cx:toast("info", "AgentSwitch: " .. count .. " navigation shortcuts changed")
end
tern.command({ id = "enable_navigation", title = "AgentSwitch: Enable Ctrl-J/K navigation", run = function(cx) navigationOverrides(cx, true) end })
tern.command({ id = "reset_navigation", title = "AgentSwitch: Reset Ctrl-J/K navigation", run = function(cx) navigationOverrides(cx, false) end })

-- Tern 1.0.1 drops the plugin keymap layer whenever settings.json changes.
-- Re-registering our launcher commands rebuilds the layer without touching
-- other plugins or requiring a reload.
local function ensurePluginLayer(cx)
    if not cx or not cx.actions then return end
    local keys = cx.actions:keys()
    for _, chord in ipairs(launchKeys.pick) do
        local acts = keys[chord]
        if not acts or #acts == 0 then
            registerLaunchers()
            return
        end
    end
end

-- tmux last-pane is the previously focused block in this tab, not the
-- previous entry in layout order. Only remember focus observed by Tern.
local current, previous = {}, {}
local function remember(tab, pane)
    if tab and current[tab] ~= pane then
        previous[tab], current[tab] = current[tab], pane
    end
end
tern.on("window_start", function(cx)
    ensurePluginLayer(cx)
    local id = cx.session:focused()
    local info = id and cx.session:pane(id)
    if info then remember(info.tab, id) end
end)
tern.on("focus", function(ev, cx)
    focusGeneration += 1
    remember(ev.tab, ev.pane)
    if popupPane then
        if not cx.session:pane(popupPane) then
            popupPane = nil
            setPopupCSS(false)
        else
            setPopupCSS(ev.pane == popupPane)
        end
    end
    ensurePluginLayer(cx)
end)
tern.on("pane_created", function(_ev, cx) ensurePluginLayer(cx) end)
tern.on("pane_closed", function(ev, cx)
    if ev.pane == popupPane then
        popupPane = nil
        setPopupCSS(false)
    end
    ensurePluginLayer(cx)
end)
tern.on("tab_created", function(_ev, cx) ensurePluginLayer(cx) end)
tern.on("tab_closed", function(ev) current[ev.tab], previous[ev.tab] = nil, nil end)
tern.on("unload", function() setPopupCSS(false) end)
local function lastPane(cx)
    local pane = cx.session:focused()
    local info = pane and cx.session:pane(pane)
    local id = info and previous[info.tab]
    local other = id and cx.session:pane(id)
    if other and other.tab == info.tab and not other.parked then cx.layout:focus(id) end
end

for chord, action in pairs(config.keys) do
    local key, direction = action:match("^navigator (%S+) ([LDUR])$")
    -- A sequence consumes the prefix once. Keep Ctrl down across both
    -- strokes so subsequent OS repeats reach the normal navigator. Never
    -- intercept plain letters or change the user's keymap during a hold.
    local prefix, letter = chord:match("^(ctrl%+[^>]+)>([hjkl])$")
    if prefix and action:match("^focus_pane:") then
        tern.bind(chord, action)
        local ctrl = "ctrl+" .. letter
        local held = prefix .. ">" .. ctrl
        local nav = config.keys[ctrl]
        local dir = nav and nav:match("^navigator %S+ ([LDUR])$")
        if not config.keys[held] and (nav == action or (dir and action == "focus_pane:" .. directions[dir])) then
            tern.bind(held, action)
        end
    elseif action == "plugin.agentswitch.pick" then
        table.insert(launchKeys.pick, chord)
    elseif action == "plugin.agentswitch.new" then
        table.insert(launchKeys.new, chord)
    elseif action == "plugin.agentswitch.yank" then
        table.insert(launchKeys.yank, chord)
    elseif editor[chord] and action:match("^focus_pane:") then
        tern.command({ id = "nav_" .. chord:sub(-1), title = "AgentSwitch: Navigate " .. action:sub(12),
            run = function(cx) cx:action(action) end })
    elseif key and editor[chord] then
        tern.command({ id = "nav_" .. chord:sub(-1), title = "AgentSwitch: Navigate " .. directions[direction],
            run = function(cx) navigate(cx, key, direction) end })
    elseif key then
        tern.bind(chord, function(cx) navigate(cx, key, direction) end)
    elseif action == "last-pane" then
        tern.bind(chord, lastPane)
    elseif action == "switch-client -n" or action == "switch-client -p" then
        tern.bind(chord, function(cx) cycle(cx, action == "switch-client -n" and 1 or -1) end)
    else
        tern.bind(chord, action)
    end
end
registerLaunchers()
