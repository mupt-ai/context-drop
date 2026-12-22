// exclusive runs work after whatever is already running under the same key, so one agent's calls go one at a time.
const chains = new Map<string, Promise<unknown>>();

export function exclusive<T>(key: string, work: () => Promise<T>): Promise<T> {
	const run = (chains.get(key) ?? Promise.resolve()).catch(() => {}).then(work);
	const tail = run.catch(() => {});
	chains.set(key, tail);
	void tail.then(() => chains.get(key) === tail && chains.delete(key));
	return run;
}

/** HttpError is a call the worker refuses, with the status it answers and, where the server tells them apart, a code. */
export class HttpError extends Error {
	status: number;
	code?: string;
	constructor(status: number, message: string, code?: string) {
		super(message);
		this.status = status;
		this.code = code;
	}
}

export const messageOf = (error: unknown): string => (error instanceof Error ? error.message : String(error));
