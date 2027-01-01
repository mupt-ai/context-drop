# Isolated questions: agents.ask

The agents mod advertises the ask alias only when the server operator sets CDROP_ASK_URL (full HTTPS Chat Completions endpoint), CDROP_ASK_MODEL and CDROP_ASK_API_KEY. Leave all three unset to disable. Never distribute the provider key to clients.

    cdrop ask agent:ID 'Which checks failed?' --send-context --print-json

Input: {"target":"agent:ID","question":"Which checks failed?","send-context":true}. Only direct person or enrolled machine callers with snapshot access may invoke. Names and ID prefixes must be unambiguous. The model sees the question and up to the latest 16 KiB of potentially sensitive, unredacted output. This is not a transcript. The truncated field reports only clipping by this method. Provider retention policy applies despite store:false.

## Complete transcript (opt-in only)

    cdrop ask agent:ID 'What did we agree first?' --context transcript --send-context --send-transcript --print-json

Use `"context":"transcript"` and `"send-transcript":true` **in addition to** `"send-context":true`. The model receives the question and the entire latest reported user/assistant text copy instead of output. It may contain sensitive text. The provider's retention policy still applies. A successful answer has `source:"transcript"` and `truncated:false`. No partial copies, clipping or fallback to snapshots. Omitting context or selecting `snapshot` uses the default above; mixing snapshot mode with transcript consent is invalid.

Only an opted-in local registration's assigned machine may supply this copy via agents.report. Send `transcript` (nonblank text, at most 128 KiB in UTF-8) and `transcript_complete:true` together. The machine attests to all user/assistant text through the latest completed turn; do not include reasoning, tool traffic, private journals or host files. Omit both fields on incomplete, unsupported or oversized capture. Each accepted report replaces the stored copy or clears it when omitted. Invalid reports are rejected without updating the prior report. The last copy persists in organization storage until replaced, cleared or the agent row is deleted.

Worker claims (including hires) cannot supply copies. Discovery and snapshot reads never include them. Only the direct owner or assigned machine can ask with a copy, and the reporting machine must still be authorized.

Neither mode uses tools, writes to the session or contacts the live agent. For live mail use messages.ask explicitly.
