-- The last entry carries the current generation even across status hints.
-- Keeping this small amount of routing data in the stream lets us reject
-- late writes after an end or draft expiry without a permanent lock key.
local stream, draft = KEYS[1], KEYS[2]
local maxLen, streamTTL, draftTTL = ARGV[1], ARGV[2], ARGV[3]
local frame, kind, turn, gen, ordering = ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8]
local branch, message, parent, text, prefixLen = ARGV[9], ARGV[10], ARGV[11], ARGV[12], ARGV[13]
local last = redis.call('XREVRANGE', stream, '+', '-', 'COUNT', 1)
local previous = '0-0'
local live = {turn = '', gen = '', ordering = '', open = '0'}
if last[1] then
    previous = last[1][1]
    local fields = last[1][2]
    for i = 1, #fields, 2 do live[fields[i]] = fields[i+1] end
end

local closedTurn = live.closedTurn or ''
local write, clear = false, false
if gen ~= '' then
    local current = redis.call('HGET', draft, 'gen')
    -- Redis can evict either key independently. A surviving draft still
    -- identifies the worker allowed to repair or close this generation.
    local lostStream = live.gen == '' and current
    if lostStream then
        live = {turn = turn, gen = current, open = '1',
                ordering = redis.call('HGET', draft, 'ordering') or ''}
    end
    local same = live.turn == turn and live.gen == gen
    local ended = same and live.open == '0'
    if kind == 'TEXT_MESSAGE_START' or kind == 'TEXT_RESET' then
        -- A retry can finish provider setup first. Use Temporal's schedule
        -- time and attempt number to order competing generations. A reset
        -- may also be the first frame after losing a start acknowledgement.
        if turn == closedTurn or ended or (same and kind == 'TEXT_MESSAGE_START') then return 0 end
        if not same and live.gen ~= '' then
            local newer = ordering > live.ordering
            -- A producer without scheduler metadata can explicitly start
            -- a span, but its repair must never replace a different one.
            local unordered = ordering == '' and live.ordering == ''
            if not newer and not (unordered and kind == 'TEXT_MESSAGE_START') then return 0 end
        end
        live = {turn = turn, gen = gen, ordering = ordering, open = '1'}
        write = true
    elseif kind == 'TEXT_MESSAGE_CONTENT' then
        -- A lost draft or a repeated delta needs a full replacement.
        if lostStream or not same or ended or current ~= gen
           or redis.call('HSTRLEN', draft, 'text') ~= tonumber(prefixLen) then return 0 end
        write = true
    elseif kind == 'TEXT_MESSAGE_END' or kind == 'REFRESH' then
        if not same or (current and current ~= gen) then return 0 end
        live.open = '0'
        clear = current == gen
    else
        return 0
    end
elseif kind == 'RUN_FINISHED' or kind == 'RUN_ERROR' then
    -- A turn can end before a stuck provider emits its first frame.
    -- Remember the last closed turn without clearing an unrelated draft.
    closedTurn = turn
    if live.turn == turn then live.open = '0' end
end

-- MAXLEN is exact. Only the server generates cursors. Redis expiry is
-- refreshed by writes, never by readers keeping an idle tab open.
local cursor = redis.call('XADD', stream, 'MAXLEN', maxLen, '*',
    'frame', frame, 'prev', previous, 'turn', live.turn, 'gen', live.gen,
    'ordering', live.ordering, 'open', live.open, 'closedTurn', closedTurn)
redis.call('PEXPIRE', stream, streamTTL)
if write then
    redis.call('HSET', draft, 'branch', branch, 'parent', parent, 'message', message,
        'gen', gen, 'ordering', ordering, 'text', text, 'cursor', cursor)
    redis.call('PEXPIRE', draft, draftTTL)
elseif clear then
    redis.call('DEL', draft)
end
return 1
