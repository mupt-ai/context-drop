# Isolated questions: agents.ask

The agents mod advertises the ask alias only when the server operator sets CDROP_ASK_URL (full HTTPS Chat Completions endpoint), CDROP_ASK_MODEL and CDROP_ASK_API_KEY. Leave all three unset to disable. Never distribute the provider key to clients.

    cdrop ask agent:ID 'Which checks failed?' --send-context --print-json

Input: {"target":"agent:ID","question":"Which checks failed?","send-context":true}. Only direct person or enrolled machine callers with snapshot access may invoke. Names and ID prefixes must be unambiguous. The model sees the question and up to the latest 16 KiB of potentially sensitive, unredacted output. This is not a transcript. The truncated field reports only clipping by this method. Provider retention policy applies despite store:false.

No tools, writes or live agent contact. For live mail use messages.ask explicitly.
