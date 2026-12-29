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
local function paint(s)
  api.nvim_buf_clear_namespace(buf, ns, 0, -1)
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
  paint(s)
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
-- noselect also prevents insertion. Adding noinsert would make Enter select.
local opts = 'menuone,noselect'
local nvim11 = vim.fn.has('nvim-0.11') == 1
if nvim11 then bo.completeopt = opts end
-- On versions with native autocompletion, don't also start keyword matches.
if vim.fn.exists('+autocomplete') == 1 then bo.autocomplete = false end
local typed, ax_menu
local function clear_menu()
  if ax_menu and ax_menu.listener then vim.on_key(nil, ax_menu.listener) end
  ax_menu = nil
end
local function complete(s)
  if not s then return end
  local pos = position()
  local start, items, finish = unpack(vim.rpcrequest(1, 'ax_complete', s, pos))
  local col = vim.fn.col('.') - (pos - start)
  if col < 1 or #items == 0 then return end
  -- Neovim sizes the whole label column from the longest signature.
  local width = math.max(10, math.min(28, math.floor(api.nvim_win_get_width(0) / 2)))
  for _, item in ipairs(items) do
    item.icase = 1
    if finish > pos then item.user_data = 'axql' end
    if #item.abbr > width and vim.fn.strdisplaywidth(item.abbr) > width then
      item.abbr = vim.fn.strcharpart(item.abbr, 0, width - 1) .. '…'
    end
  end
  if nvim11 then
    vim.fn.complete(col, items)
  else
    -- 0.10 has no local completeopt. Scope it to the synchronous call,
    -- without firing OptionSet or leaving the user's option changed.
    local saved = vim.o.completeopt
    vim.cmd('noautocmd set completeopt=' .. opts)
    local ok, err = pcall(vim.fn.complete, col, items)
    vim.cmd('noautocmd set completeopt=' .. saved)
    if not ok then error(err) end
  end
  clear_menu()
  if vim.fn.pumvisible() == 0 then return end
  -- complete() replaces only the prefix. Keep the rest of the shared byte
  -- span intact while navigating, including any closing quote.
  ax_menu = {start=start, suffix=s:sub(pos + 1, finish)}
  if not nvim11 and finish > pos then
    -- 0.10 lacks CompleteDone's reason and retains completed_item even on
    -- discard. Observe the mapped accept key without overriding any mapping.
    local accept = vim.keycode('<C-y>')
    ax_menu.listener = vim.on_key(function(key) ax_menu.accept = key == accept end)
  end
end
-- Popup navigation, cancellation, paste and programmatic edits can all fire
-- TextChangedI/P. Only fresh typing should start or refresh our completion.
api.nvim_create_autocmd('InsertCharPre', {buffer=buf, callback=function() typed = true end})
api.nvim_create_autocmd('InsertLeave', {buffer=buf, callback=function()
  typed = false
  clear_menu()
end})
api.nvim_create_autocmd('CompleteDone', {buffer=buf, callback=function()
  local menu = ax_menu
  clear_menu()
  if not menu or menu.suffix == '' then return end
  if vim.v.event.reason ~= 'accept' and not menu.accept then return end
  local item = vim.v.completed_item
  if item.user_data ~= 'axql' then return end
  local row, col = unpack(api.nvim_win_get_cursor(0))
  if offset(row, col) ~= menu.start + #item.word then return end
  local last = col + #menu.suffix
  if api.nvim_get_current_line():sub(col + 1, last) == menu.suffix then
    api.nvim_buf_set_text(buf, row - 1, col, row - 1, last, {})
  end
end})
api.nvim_create_autocmd({'TextChanged','TextChangedI','TextChangedP'}, {buffer=buf, callback=function(event)
  local s = text()
  paint(s)
  local refresh = typed and event.event ~= 'TextChanged' and vim.fn.mode() == 'i'
  typed = false
  if refresh and (ax_menu or vim.fn.pumvisible() == 0) then complete(s) end
end})
vim.keymap.set('i', '<Tab>', function()
  if vim.fn.pumvisible() == 1 then
    api.nvim_feedkeys(api.nvim_replace_termcodes('<C-n>', true, false, true), 'in', false)
  else
    complete(text())
  end
end, {buffer=buf, desc='AXQL completion'})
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
