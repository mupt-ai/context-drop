const chains = new Map<string, Promise<unknown>>();

export function exclusive<T>(key: string, work: () => Promise<T>): Promise<T> {
	const run = (chains.get(key) ?? Promise.resolve()).catch(() => {}).then(work);
	const tail = run.catch(() => {});
	chains.set(key, tail);
	void tail.then(() => chains.get(key) === tail && chains.delete(key));
	return run;
}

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
