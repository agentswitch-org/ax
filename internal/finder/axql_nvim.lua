-- Loaded after VimEnter. Arguments are RPC values, never Ex or Lua source.
local name, initial, cursor, limit = ...
local api = vim.api
assert(vim.fn.has('nvim-0.10') == 1, 'Neovim 0.10 or newer required')
local buf = api.nvim_create_buf(true, false)
api.nvim_set_current_buf(buf)
local bo = vim.bo[buf]
bo.buftype, bo.swapfile, bo.undofile, bo.modeline = 'acwrite', false, false, false
api.nvim_buf_set_name(buf, name)
bo.filetype = 'axql'
bo.expandtab, bo.shiftwidth, bo.softtabstop = true, 2, 2
local ns = api.nvim_create_namespace('axql')
local function text()
  if api.nvim_buf_get_offset(buf, api.nvim_buf_line_count(buf)) > limit + 1 then return nil end
  return table.concat(api.nvim_buf_get_lines(buf, 0, -1, false), '\n')
end
local function offset(line, col)
  return api.nvim_buf_get_offset(buf, line - 1) + col
end
local function position()
  local p = api.nvim_win_get_cursor(0)
  return offset(p[1], p[2])
end
local function paint()
  api.nvim_buf_clear_namespace(buf, ns, 0, -1)
  local s = text()
  if not s then return end
  local spans = vim.rpcrequest(1, 'ax_highlight', s)
  for _, h in ipairs(spans) do
    api.nvim_buf_set_extmark(buf, ns, h[1], h[2], {end_row=h[3], end_col=h[4], hl_group=h[5]})
  end
end
local function load(s, pos)
  local lines = vim.split(s, '\n', {plain=true})
  api.nvim_buf_set_lines(buf, 0, -1, false, lines)
  bo.modified = false
  local row = 1
  while pos > #lines[row] do
    pos = pos - #lines[row] - 1
    row = row + 1
  end
  api.nvim_win_set_cursor(0, {row, pos})
  paint()
  vim.cmd(pos == #lines[row] and 'startinsert!' or 'startinsert')
end
local function snapshot()
  local mode = vim.fn.mode()
  if api.nvim_get_current_buf() ~= buf or not ({n=true,i=true,R=true,v=true,V=true,['\022']=true})[mode] then return {active=false} end
  local s = text()
  local result = {active=true, oversized=not s, text=s, cursor=position(), modified=bo.modified, mode=mode}
  if s and (mode == 'v' or mode == 'V' or mode == '\022') then
    local a, b = vim.fn.getpos('v'), vim.fn.getpos('.')
    local opts = {type=mode, exclusive=vim.o.selection == 'exclusive'}
    result.selection = table.concat(vim.fn.getregion(a, b, opts), '\n')
    result.start = math.min(offset(a[2],a[3]-1), offset(b[2],b[3]-1))
    if mode == 'V' then result.start = offset(math.min(a[2],b[2]),0) end
  end
  return result
end
-- acwrite keeps native modified-buffer checks, including :q, :wq and :q!.
-- Only acknowledge a write after AX has atomically saved the private draft.
api.nvim_create_autocmd('BufWriteCmd', {buffer=buf, callback=function(event)
  if event.match ~= name then error('Use Ctrl-S to save a named AXQL query') end
  local s = assert(text(), 'AXQL worksheet exceeds byte limit')
  local err = vim.rpcrequest(1, 'ax_write', s, position())
  if err ~= '' then error(err) end
  bo.modified = false
end})
api.nvim_create_autocmd('VimLeavePre', {callback=function()
  if vim.v.dying == 0 then vim.rpcrequest(1, 'ax_quit') end
end})
api.nvim_create_autocmd({'TextChanged','TextChangedI','TextChangedP'}, {buffer=buf, callback=paint})
local function complete()
  if vim.fn.pumvisible() == 1 then
    api.nvim_feedkeys(api.nvim_replace_termcodes('<C-n>', true, false, true), 'n', false)
    return
  end
  local s = text()
  if not s then return end
  local pos = position()
  local items = vim.rpcrequest(1, 'ax_complete', s, pos)
  if #items[2] > 0 then vim.fn.complete(vim.fn.col('.') - (pos-items[1]), items[2]) end
end
vim.keymap.set('i', '<Tab>', complete, {buffer=buf, desc='AXQL completion'})
-- Let Neovim resolve pending commands, other buffers and non-Normal modes.
vim.keymap.set('n', 'J', function()
  vim.rpcrequest(1, 'ax_results', position())
end, {buffer=buf, desc='Focus AXQL results'})
vim.keymap.set('n', 'K', '<Nop>', {buffer=buf, desc='AXQL worksheet is the top pane'})
_G.ax_worksheet = {snapshot=snapshot}
load(initial, cursor)
api.nvim_buf_attach(buf, false, {on_lines=function()
  local s = text()
  if s then vim.rpcrequest(1, 'ax_change', s, position()) end
end})
