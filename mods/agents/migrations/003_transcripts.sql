-- Separate from agents: even older discovery queries project to_jsonb(agents).
CREATE TABLE ask_transcripts (
 agent_id text PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE,
 body text CHECK (octet_length(body) BETWEEN 1 AND 131072)
);
