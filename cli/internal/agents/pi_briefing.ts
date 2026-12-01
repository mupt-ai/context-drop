// Context Drop briefing for Pi. Installed by `context-drop setup agents`.
//
// Before a new session's first run, this tells the model what Context Drop is
// for and which agent sessions are running on this machine, as
// `context-drop briefing` prints it. A resumed session already has the message.
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

export default function (pi: ExtensionAPI) {
	let briefed = false;
	pi.on("session_start", async (event: any) => {
		briefed = event?.reason === "resume" || event?.reason === "reload";
	});
	pi.on("before_agent_start", async (_event, ctx: any) => {
		if (briefed) return;
		briefed = true;
		try {
			const result = await pi.exec("context-drop", ["briefing", "--cwd", ctx.cwd], { timeout: 5000 });
			const text = (result.stdout ?? "").trim();
			if (result.code !== 0 || !text) return;
			return { message: { customType: "context-drop-briefing", content: text, display: false } };
		} catch {
			// The briefing is best effort; the session starts without it.
		}
	});
}
