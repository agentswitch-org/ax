-- Loaded inside the managed do block. The client resolves sequences; a
-- forwarded key carries its source block and is delivered on press or repeat.
local function checked(result, err)
    if err then error(err, 0) end
    return result
end

local function focused(ctx)
    if ctx.server or not ctx.session_id or not ctx.block_id then return end
    local view = checked(rex.session.view{})
    for _, window in ipairs(view.windows) do
        if window.window_id == view.active_window_id and window.focused_block_id == ctx.block_id then
            for _, layer in ipairs(window.layers) do
                for _, block in ipairs(layer.blocks) do
                    if block.block_id == ctx.block_id then return window, layer, block end
                end
            end
        end
    end
end

local function process(ctx)
    return checked(rex.call("block.method", {
        session_id = ctx.session_id, block_id = ctx.block_id, method = "process",
    }))
end

local popup
local function launch(ctx, window, block, verb)
    if block.block_id == popup then return end
    local p = process(ctx)
    -- A config reload discards the in-memory ID while a picker can stay open.
    if block.label == "AgentSwitch" and p.child and
        (p.child.path == config.command or p.child.invoked_path == config.command or p.child.argv0 == config.command) then return end
    local cwd = (p.foreground and p.foreground.cwd) or (p.child and p.child.cwd)
    -- Rex 1.0.1 omits ctx.client_id. Reattaching this key's connection
    -- to its own session is idempotent and returns the invoking client.
    local client = ctx.client_id or checked(rex.call("session.attach", {session_id = ctx.session_id})).client_id
    local result = checked(rex.session.new_layer{
        window_id = window.window_id, bounds = {0.05, 0.075, 0.9, 0.85}, focus = true,
        layout = rex.layout.block{
            flavor = "com.superlogical.terminal.shell", label = "AgentSwitch",
            options = {
                shell = "none", login = false, command = {config.command, verb}, cwd = cwd,
                env = {
                    AX_REX_ORIGIN = ctx.block_id, AX_REX_ORIGIN_SESSION = ctx.session_id,
                    AX_REX_ORIGIN_WINDOW = window.window_id, AX_REX_CLIENT = assert(client),
                },
                exit = { on_completion = true, quick_exit_threshold_ms = 0 },
            },
        },
    })
    popup = result.block_ids[1]
end

-- The server identifies a divider by one block on either side. Walk out
-- from the focused leaf to its nearest divider on the requested axis.
local function divider(node, id, axis)
    if not node.split then return node.block_id == id end
    local s = node.split
    local found, border = divider(s.before, id, axis)
    if not found then found, border = divider(s.after, id, axis) end
    if found and not border and s.direction == axis then border = s end
    return found, border
end

local function leaf(node)
    while node.split do node = node.split.before end
    return node.block_id
end

local function resize(ctx, layer, args)
    local d = args.direction
    local axis = (d == "left" or d == "right") and "horizontal" or "vertical"
    local _, s = divider(layer.layout, ctx.block_id, axis)
    if not s then return end
    local delta = (args.amount or 5) / 100
    if d == "left" or d == "up" then delta = -delta end
    local ratio = s.ratio + delta
    if ratio <= 0 or ratio >= 1 then return end
    checked(rex.session.resize_pane{
        direction = axis, ratio = ratio,
        before_block_id = leaf(s.before), after_block_id = leaf(s.after),
    })
end

local function bind(key, binding)
    local action, args = binding.action, binding.args
    local splitHere = action == "pane.split" and binding.ir:find(" -c ", 1, true)
    if action ~= "ax_pick" and action ~= "ax_new" and action ~= "ax_navigate"
        and action ~= "pane.focus" and action ~= "pane.resize"
        and action ~= "focus_history.reverse" and not splitHere then
        if args then rex.bind(key, action, args) else rex.bind(key, action) end
        return
    end
    rex.bind(key, function(ctx, ev)
        local window, layer, block = focused(ctx)
        if not window then return true end
        if action == "ax_pick" or action == "ax_new" then
            if ev.action ~= "repeat" then launch(ctx, window, block, action == "ax_pick" and "pick" or "new") end
        elseif action == "focus_history.reverse" then
            -- Without a cursor, repeated presses toggle the two most recent
            -- blocks. Never follow the caller's history into another window.
            if ev.action ~= "repeat" then
                checked(rex.call(action, {session_id = ctx.session_id, window_id = window.window_id}))
            end
        elseif splitHere then
            if ev.action == "repeat" then return true end
            local p = process(ctx)
            local cwd = (p.foreground and p.foreground.cwd) or (p.child and p.child.cwd)
            checked(rex.session.new_split{
                anchor_id = ctx.block_id, side = "after", focus = true,
                direction = args.direction == "right" and "horizontal" or "vertical",
                layout = rex.layout.block{flavor = "com.superlogical.terminal.shell", options = {cwd = cwd}},
            })
        elseif action == "pane.resize" then
            resize(ctx, layer, args)
        else
            if action == "ax_navigate" then
                local fg = process(ctx).foreground
                if fg and (fg.name == "vim" or fg.name == "nvim" or fg.name == "fzf") then return false end
            end
            checked(rex.session.focus_direction{direction = args.direction, wrap = false})
        end
        return true
    end)
end

-- Drop only exact duplicates from this load. Unconditionally unbinding a
-- key also removes client defaults and produces warnings for absent keys.
for _, old in ipairs(rex.bindings()) do
    if not old.mode and config.keys[old.key] then rex.unbind(old) end
end
for key, binding in pairs(config.keys) do bind(key, binding) end
