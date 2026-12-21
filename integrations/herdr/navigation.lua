if vim.env.TMUX or vim.env.ZELLIJ then
	return
end

local function focus_command()
	if vim.env.HERDR_SOCKET_PATH and vim.env.HERDR_PANE_ID and vim.fn.executable("herdr") == 1 then
		return { "herdr", "pane", "focus", "--pane", vim.env.HERDR_PANE_ID, "--direction" }
	end
	if vim.env.HC_TERMINAL_ID and vim.fn.executable("ax") == 1 and vim.fn.executable("herdr-app") == 1 then
		local host = vim.system({ "ax", "bindings", "host" }, { text = true, timeout = 2000 }):wait()
		if host.code == 0 and vim.trim(host.stdout) == "herdr-app" then
			return { "herdr-app", "do", "pane.go", "--direction" }
		end
	end
end

local focus = focus_command()
if not focus then
	return
end

local mappings = {
	{ lhs = "<C-h>", wincmd = "h", direction = "left" },
	{ lhs = "<C-j>", wincmd = "j", direction = "down" },
	{ lhs = "<C-k>", wincmd = "k", direction = "up" },
	{ lhs = "<C-l>", wincmd = "l", direction = "right" },
	{ lhs = "<C-Left>", wincmd = "h", direction = "left" },
	{ lhs = "<C-Right>", wincmd = "l", direction = "right" },
}

for _, m in ipairs(mappings) do
	vim.keymap.set("n", m.lhs, function()
		local window = vim.api.nvim_get_current_win()
		vim.cmd.wincmd(m.wincmd)
		if vim.api.nvim_get_current_win() ~= window then
			return
		end
		local args = vim.list_extend(vim.deepcopy(focus), { m.direction })
		local result = vim.system(args, { text = true, timeout = 3000 }):wait()
		if result.code ~= 0 then
			vim.notify(vim.trim((result.stderr or "") .. (result.stdout or "")), vim.log.levels.ERROR)
		end
	end, { silent = true })
end
