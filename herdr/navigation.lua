if vim.env.TMUX or vim.env.ZELLIJ then
	return
end

local function focus_command()
	if vim.env.HERDR_SOCKET_PATH and vim.env.HERDR_PANE_ID then
		return { "herdr", "pane", "focus", "--pane", vim.env.HERDR_PANE_ID, "--direction" }
	end
	if vim.env.HC_TERMINAL_ID and vim.fn.executable("ax") == 1 then
		local host = vim.system({ "ax", "bindings", "host" }, { text = true }):wait()
		if host.code == 0 and vim.trim(host.stdout) == "herdr-app" then
			return { "herdr-app", "do", "pane.go", "--direction" }
		end
	end
end

local focus = focus_command()
if not focus then
	return
end

for key, direction in pairs({ h = "left", j = "down", k = "up", l = "right" }) do
	vim.keymap.set("n", "<C-" .. key .. ">", function()
		local window = vim.api.nvim_get_current_win()
		vim.cmd.wincmd(key)
		if vim.api.nvim_get_current_win() ~= window then
			return
		end
		local args = vim.list_extend(vim.deepcopy(focus), { direction })
		local result = vim.system(args, { text = true }):wait()
		if result.code ~= 0 then
			vim.notify(vim.trim(result.stderr .. result.stdout), vim.log.levels.ERROR)
		end
	end, { silent = true })
end
