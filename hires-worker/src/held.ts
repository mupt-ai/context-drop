// The writes an agent's copy still holds, which is all a checkpoint of it has to keep: of every write made to it, those
// nothing later took the place of. A conversation's entries all stay (compaction drops none), and so does each document
// that can be read as it was; a task, a submission, or a document kept only as it is now is as it was last written.
import type { StorageWrite } from "@earendil-works/pi-durable";
import type { Batch } from "./journal.ts";

export class Held {
	/** The seq of the last batch. */
	#seq = 0;
	// By the record each is of, or the document and what was done to it. One written again moves to the end, so these stay
	// in the order they were made. They are the objects the copy's memory holds, not others.
	readonly #writes = new Map<string, { seq: number; write: StorageWrite }>();
	readonly #documents = new Map<number, { latest: boolean; changes: string[] }>();

	/** add takes a batch's writes as MemoryStorage prepared them, which it has checked. */
	add({ seq, writes }: Batch) {
		this.#seq = seq;
		for (const write of writes) {
			const key = this.#place(seq, write);
			this.#writes.delete(key);
			this.#writes.set(key, { seq, write });
		}
	}

	// #place is the key a write is held under, once those it takes the place of are dropped.
	#place(seq: number, write: StorageWrite): string {
		switch (write.type) {
			case "conversation":
			case "entry":
			case "task":
			case "submission":
				return String(write.value.id);
			case "document.create": {
				const { id, scope, history } = write.record;
				this.#documents.set(id, { latest: scope.kind !== "conversation" || history === "latest", changes: [] });
				return String(id);
			}
			case "document.change": {
				const document = this.#document(write.id);
				if (document.latest && write.content.kind === "base") this.#drop(document.changes);
				document.changes.push(`${write.id}/${seq}`);
				return `${write.id}/${seq}`;
			}
			case "document.retire": {
				const document = this.#document(write.id);
				if (document.latest) this.#drop(document.changes);
				return `${write.id}/retired`;
			}
			case "document.copy":
				throw new Error("a prepared batch has no copies of documents: each is created with what it copied");
		}
	}

	#document(id: number) {
		const document = this.#documents.get(id);
		if (!document) throw new Error(`a write to document ${id}, which was not created`);
		return document;
	}

	#drop(changes: string[]) {
		for (const key of changes.splice(0)) this.#writes.delete(key);
	}

	/** batches are the writes held, each at the seq it was made at. The last one is at the last seq there was, with
	 * no writes when none of it is held, so whoever applies them goes on from the same place. */
	*batches(): Generator<Batch> {
		let batch: Batch = { seq: 0, writes: [] };
		for (const { seq, write } of this.#writes.values()) {
			if (seq !== batch.seq) {
				if (batch.writes.length > 0) yield batch;
				batch = { seq, writes: [] };
			}
			batch.writes.push(write);
		}
		if (batch.writes.length > 0) yield batch;
		if (batch.seq < this.#seq) yield { seq: this.#seq, writes: [] };
	}
}
