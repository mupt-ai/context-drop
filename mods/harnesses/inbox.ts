import { createConnection, type Socket } from "node:net";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

// sendUserMessage returns void even when dispatch later fails. Wait for the
// actual user message before acknowledging, and never replay an uncertain send.
export default function (pi: ExtensionAPI) {
    const path = process.env.CDROP_INBOX_SOCKET;
    if (!path) return;
    let timer: ReturnType<typeof setInterval> | undefined;
    let socket: Socket | undefined;
    let pending: { id: string; text: string } | undefined;
    function stop() {
        clearInterval(timer);
        socket?.destroy();
        socket = undefined;
    }
    pi.on("session_shutdown", stop);
    pi.on("message_start", ({message}) => {
        if (!pending || message.role !== "user") return;
        const text = typeof message.content === "string" ? message.content :
            message.content.map(p => p.type === "text" ? p.text : "").join("");
        if (text !== pending.text) return;
        socket?.end(JSON.stringify({accepted: pending.id}) + "\n");
        pending = undefined;
    });
    pi.on("session_start", (_, ctx) => {
        stop();
        const poll = () => {
            if (socket || pending || !ctx.isIdle()) return;
            const s = socket = createConnection(path);
            s.on("error", () => s.destroy());
            s.on("close", () => { if (socket === s) socket = undefined; });
            s.setTimeout(6000, () => s.destroy());
            s.setEncoding("utf8");
            let line = "";
            s.on("data", chunk => {
                line += chunk;
                if (!line.includes("\n") || socket !== s) return;
                if (!ctx.isIdle()) return s.destroy();
                try {
                    const {id, text} = JSON.parse(line);
                    pending = {id, text};
                    pi.sendUserMessage(text);
                } catch {
                    s.destroy();
                }
            });
        };
        timer = setInterval(poll, 1000);
        timer.unref();
    });
}
