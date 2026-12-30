// scripts.ts — GENERATED from ../../lua by `make scripts`. Do not edit.
//
// The atomic commit, shared byte for byte with the Go engine. What it does and why it runs
// in the server is documented in the script itself. test/spec.test.ts fails if this file
// and lua/ differ.

export const commit = String.raw`-- commit: apply a batch of document writes, all of them or none.
--
-- This is the only place dopdb writes a Hash document. Document, unique claims,
-- owner index and change event move together, inside the server, so no crash and
-- no concurrent writer can leave them disagreeing.
--
-- KEYS[1]   the documents hash
-- KEYS[2..] every unique hash and owner set the batch touches
-- ARGV[1]   the change channel
-- ARGV[2]   number of operations, then for each operation:
--   id, mode, expected, action, document, event, owner,
--   nclaim, (key index, slot)*, nfree, (key index, slot)*, set-add, set-remove
--
--   mode     '*' whatever is stored | '0' nothing stored | '=' exactly the expected bytes
--   action   's' store | 'd' delete | 'n' neither (index maintenance only)
--   event    'u' for an update; anything else means insert/replace, decided here
--   set-add / set-remove   key index of an owner set, or 0
--
-- Returns {'ok', flags, unpublished}   flags: one char per op, '1' = id existed
--         {'stale', op}                an expectation failed; nothing was written
--         {'dup', op, key index}       a unique value is taken; nothing was written
local docs, channel = KEYS[1], ARGV[1]
local p = 3
local function nxt() p = p + 1; return ARGV[p - 1] end
local function pairs_of()
  local out = {}
  for i = 1, tonumber(nxt()) do
    local k = tonumber(nxt()); out[i] = { k, nxt() }
  end
  return out
end

local ops = {}
for i = 1, tonumber(ARGV[2]) do
  local o = { id = nxt(), mode = nxt(), expect = nxt(), act = nxt(), doc = nxt(), ev = nxt(), owner = nxt() }
  o.claim = pairs_of(); o.free = pairs_of()
  o.add = tonumber(nxt()); o.rem = tonumber(nxt())
  ops[i] = o
end

-- 1. check everything before touching anything
for i, o in ipairs(ops) do
  if o.mode ~= '*' then
    local cur = redis.call('HGET', docs, o.id)
    if o.mode == '0' then
      if cur then return { 'stale', i } end
    elseif cur ~= o.expect then
      return { 'stale', i }
    end
  end
end
local freed, taken = {}, {}
for _, o in ipairs(ops) do
  for _, f in ipairs(o.free) do freed[f[1] .. '\0' .. f[2]] = o.id end
end
for i, o in ipairs(ops) do
  for _, c in ipairs(o.claim) do
    local at = c[1] .. '\0' .. c[2]
    if taken[at] and taken[at] ~= o.id then return { 'dup', i, c[1] } end
    local holder = redis.call('HGET', KEYS[c[1]], c[2])
    if holder and holder ~= o.id and freed[at] ~= holder then return { 'dup', i, c[1] } end
    taken[at] = o.id
  end
end

-- 2. apply: free every slot first, so two documents may swap values in one batch
for _, o in ipairs(ops) do
  for _, f in ipairs(o.free) do
    if redis.call('HGET', KEYS[f[1]], f[2]) == o.id then redis.call('HDEL', KEYS[f[1]], f[2]) end
  end
end
local flags, unpublished = {}, 0
for i, o in ipairs(ops) do
  for _, c in ipairs(o.claim) do redis.call('HSET', KEYS[c[1]], c[2], o.id) end
  if o.rem > 0 then redis.call('SREM', KEYS[o.rem], o.id) end
  if o.add > 0 then redis.call('SADD', KEYS[o.add], o.id) end
  local existed, ev = true, nil
  if o.act == 's' then
    existed = redis.call('HSET', docs, o.id, o.doc) == 0
    ev = o.ev == 'u' and 'u' or (existed and 'r' or 'i')
  elseif o.act == 'd' then
    existed = redis.call('HDEL', docs, o.id) == 1
    ev = existed and 'd' or nil
  end
  flags[i] = existed and '1' or '0'
  if ev then
    -- pcall: a server that refuses PUBLISH inside a script must not fail the
    -- write; the caller publishes instead.
    local r = redis.pcall('PUBLISH', channel, ev .. #o.id .. ':' .. o.id .. #o.owner .. ':' .. o.owner .. o.doc)
    if type(r) == 'table' and r.err then unpublished = 1 end
  end
end
return { 'ok', table.concat(flags), unpublished }
`;
