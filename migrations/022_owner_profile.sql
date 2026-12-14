-- The chat gains propose_profile. A chat created before it has the rule missing, which
-- means deny; it gains the approval rule once, and only for a chat that can still propose;
-- an owner who removed or denied proposing keeps a chat that cannot. An owner who later sets
-- another rule keeps it.
UPDATE assignments
SET policy_json = json_set(policy_json, '$.tools.propose_profile', json('{"mode":"approval"}')),
    policy_version = policy_version + 1
WHERE builtin = 'chat' AND json_extract(policy_json, '$.tools.propose_profile') IS NULL
  AND json_extract(policy_json, '$.tools.propose_assignment.mode') = 'approval';
