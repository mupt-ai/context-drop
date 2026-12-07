// exclusive runs work after whatever is already running under the same key, so one agent's calls go one at a time.
const chains = new Map<string, Promise<unknown>>();

export function exclusive<T>(key: string, work: () => Promise<T>): Promise<T> {
	const run = (chains.get(key) ?? Promise.resolve()).catch(() => {}).then(work);
	const tail = run.catch(() => {});
	chains.set(key, tail);
	void tail.then(() => chains.get(key) === tail && chains.delete(key));
	return run;
}

export const messageOf = (error: unknown): string => (error instanceof Error ? error.message : String(error));
