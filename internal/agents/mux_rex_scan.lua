-- Lists every block of every session with its processes, over the one connection `rex do` opens.
-- A session has to be attached before its blocks can be asked anything, and a block with no
-- process method (one that is not a terminal) is listed without PIDs.
local blocks = {}
local sessions = rex.call("session.list", {})
for _, s in ipairs(sessions and sessions.sessions or {}) do
  if rex.call("session.attach", {session_id = s.session_id}) then
    local list = rex.call("session.list_blocks", {session_id = s.session_id})
    for _, b in ipairs(list and list.blocks or {}) do
      local p = rex.call("block.method", {session_id = s.session_id, block_id = b.block_id, method = "process"}) or {}
      blocks[#blocks + 1] = {
        session_id = s.session_id, session = s.label, block_id = b.block_id, label = b.label, window_id = b.window_id,
        child = p.child and p.child.pid, foreground = p.foreground and p.foreground.pid,
      }
    end
  end
end
return {blocks = blocks}
