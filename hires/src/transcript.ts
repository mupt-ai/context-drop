// An agent's conversation as people read it back.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import type { Line } from "./types.ts";

type Part = { type: string; text?: string; id?: string; name?: string; arguments?: unknown };
const partText = (content: string | Part[] | undefined) =>
	typeof content === "string"
		? content
		: (content ?? [])
				.filter((p) => p.type === "text")
				.map((p) => p.text ?? "")
				.join("\n");

// What a message of an entry looks like, as far as a transcript reads it.
interface Message {
	role: string;
	timestamp?: number;
	content?: string | Part[];
	stopReason?: string;
	errorMessage?: string;
	toolCallId?: string;
	isError?: boolean;
}

function isConsoleEnvelope(text: string): boolean {
	const msgEnd = text.indexOf("</message>\n");
	if (msgEnd > 0 && text.startsWith("<message ")) {
		const openEnd = text.indexOf(">");
		if (openEnd > 0 && openEnd < msgEnd) {
			const open = text.slice(0, openEnd + 1);
			return open.includes(' source="web"') && open.includes(' reply_to="console"');
		}
	}
	const reportEnd = text.indexOf("</agent_report>\n");
	if (reportEnd > 0 && text.startsWith("<agent_report ")) {
		const openEnd = text.indexOf(">");
		if (openEnd > 0 && openEnd < reportEnd) {
			return text.slice(0, openEnd + 1).includes(' report_to="console"');
		}
	}
	return false;
}

function toolInput(name: string | undefined, args: unknown): string {
	if (name === "send" && args && typeof args === "object" && Array.isArray((args as { files?: unknown }).files)) {
		const a = args as Record<string, unknown> & { files: unknown[] };
		const files = a.files.map((f) =>
			f && typeof f === "object" ? { name: (f as { name?: unknown }).name } : f,
		);
		return JSON.stringify({ ...a, files });
	}
	return JSON.stringify(args ?? {});
}

function renderEntries(entries: readonly durable.EntryRecord[]): Line[] {
	const out: Line[] = [];
	const calls = new Map<string | undefined, Line>();
	for (const e of entries) {
		if (e.kind === "pi.reset" || e.kind === "pi.compaction") out.push({ role: "compacted", text: "" });
		for (const m of (e.model ?? []) as Message[]) {
			const time = m.timestamp ? new Date(m.timestamp).toISOString() : undefined;
			if (m.role === "user") out.push({ role: "user", text: partText(m.content), time });
			if (m.role === "assistant") {
				const said = partText(m.content);
				if (said) out.push({ role: "assistant", text: said, time });
				else if (m.stopReason === "error" && m.errorMessage) out.push({ role: "error", text: m.errorMessage, time });
				for (const part of Array.isArray(m.content) ? m.content : []) {
					if (part.type !== "toolCall") continue;
					const tool: Line = { role: "tool", name: part.name, input: toolInput(part.name, part.arguments), time };
					calls.set(part.id, tool);
					out.push(tool);
				}
			}
			if (m.role === "toolResult") {
				const tool = calls.get(m.toolCallId);
				if (tool) Object.assign(tool, { result: partText(m.content).slice(0, 400), failed: m.isError === true });
			}
		}
	}
	return out;
}

// transcript turns a conversation's latest entries into what `cdrop read` shows.
// When consoleOnly is set, scans backward across pages by turn boundary so external and web turns in a
// shared direct journal never push console turns or their answers out of the window.
export async function transcript(storage: durable.Storage, limit?: number, consoleOnly = false): Promise<Line[]> {
	const conversationId = durable.ROOT_CONVERSATION_ID;
	if (!(await storage.conversation(conversationId, ctx))) return [];
	const cap = Math.min(limit ?? 400, 2000);
	if (!consoleOnly) {
		const page = await storage.scanEntries({ conversationId }, cap, undefined, ctx);
		return renderEntries([...page.items].reverse());
	}
	const keptTurns: Line[][] = [];
	let keptLines = 0;
	let currentReversed: durable.EntryRecord[] = [];
	let cursor: durable.Cursor | undefined;
	for (;;) {
		const page = await storage.scanEntries({ conversationId }, 400, cursor, ctx);
		for (const e of page.items) {
			currentReversed.push(e);
			const user = ((e.model ?? []) as Message[]).find((m) => m.role === "user");
			if (!user) continue;
			if (isConsoleEnvelope(partText(user.content))) {
				const turnLines = renderEntries([...currentReversed].reverse());
				if (keptTurns.length > 0 && keptLines + turnLines.length > cap) {
					keptLines = cap;
					break;
				}
				keptTurns.push(turnLines);
				keptLines += turnLines.length;
			}
			currentReversed = [];
			if (keptLines >= cap) break;
		}
		if (keptLines >= cap || !page.next) break;
		cursor = page.next;
	}
	return keptTurns.reverse().flat();
}
