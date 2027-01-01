import { fstatSync, writeSync } from "node:fs";

// fd 3 is an anonymous pipe supplied only for this interactive launch. Never
// read a session file, terminal, system prompt, tool payload or environment.
export default function (pi) {
    let active = false;
    function send(event, text) {
        if (!active) return;
        try {
            const data = Buffer.from(JSON.stringify({event, text}) + "\n");
            let offset = 0;
            while (offset < data.length) {
                const n = writeSync(3, data, offset, data.length - offset);
                if (!n) {
                    active = false;
                    return;
                }
                offset += n;
            }
        } catch {
            active = false;
        }
    }
    function disable() {
        send("discard");
        active = false;
    }
    pi.on("session_start", (event, ctx) => {
        if (event.reason !== "startup" || !ctx.hasUI) return disable();
        try {
            active = fstatSync(3).isFIFO();
        } catch {
            active = false;
        }
    });
    pi.on("session_tree", disable);
    pi.on("session_shutdown", event => {
        send(event.reason === "quit" ? "quit" : "discard");
        active = false;
    });
    pi.on("agent_start", () => send("busy"));
    pi.on("message_end", ({message}) => {
        if (!active) return;
        const {role, content} = message;
        if (role !== "user" && role !== "assistant") return;
        if (message.stopReason === "error" || message.stopReason === "aborted") return disable();
        if (typeof content === "string") return send(role, content);
        if (!Array.isArray(content)) return disable();
        const text = [];
        for (const part of content) {
            if (!part) return disable();
            if (part.type === "text" && typeof part.text === "string") text.push(part.text);
            else if (role !== "assistant" || !["thinking", "toolCall"].includes(part.type)) return disable();
        }
        if (text.length) send(role, text.join("\n"));
    });
    pi.on("agent_settled", event => event.aborted ? disable() : send("settled"));
}
