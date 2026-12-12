# Embedded Context Drop

Route messages among agents your Node app runs itself. This SDK uses the host's SQLite database, not a Context Drop server. No agent, message or credential crosses into a staff org. These agents are not visible to `cdrop list`.

Use Node 24 or newer. Copy `index.ts` and the repository license into your project. Run `node --test sdk/embedded-ts/index.test.ts` from the repository root to test it.

```ts
import { DatabaseSync } from 'node:sqlite';
import { EmbeddedDrop } from './index.ts';

const drop = new EmbeddedDrop(new DatabaseSync('work.db'), 'project-12');
const editor = drop.register('editor');
const reviewer = drop.register('reviewer');
const stop = drop.onWake((recipient, thread) => console.log(recipient, thread));
editor.send({ id: 'draft:4', thread: 'draft', to: ['reviewer'], text: 'Ready for review.' });
```

The trusted host chooses the namespace, registers agents and authorizes recipients. `list()` returns registered names. Never expose the directory, database or unrestricted send methods to untrusted clients. `history(thread)` returns only messages that handle sent or received. A thread name grants no access. A reply is a new send with the same thread and an explicit audience.

Use one dispatch loop per agent. On startup, on wake and periodically, drain `pending()` in order. Commit `ack(id)` with the host's successful work in a synchronous SQLite transaction. After a failure, retry pending messages with backoff. External side effects must be idempotent. An identical send returns false without redelivery; changing a message under the same namespace and ID throws.

Wake callbacks are synchronous hints queued for the next microtask on this instance only. Finish transactions before yielding. Call `stop()` to unsubscribe. The host owns scheduling, error recovery and the database lifetime; history and registrations persist until the host removes the data.
