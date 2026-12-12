import type { DatabaseSync } from 'node:sqlite';

export interface Message {
  id: string;
  thread: string;
  from: string;
  text: string;
}

type Wake = (recipient: string, thread: string) => void;

/** Trusted host API. Give an executor its own handle, never the directory or database. */
export class EmbeddedDrop {
  readonly #db: DatabaseSync;
  readonly #space: string;
  readonly #listeners = new Set<Wake>();

  constructor(db: DatabaseSync, namespace: string) {
    if (!namespace) throw new Error('Missing namespace');
    this.#db = db;
    this.#space = namespace;
    db.exec(`
      create table if not exists cdrop_agents(space text, agent text, primary key(space,agent));
      create table if not exists cdrop_messages(
        seq integer primary key, space text not null, id text not null, thread text not null,
        sender text not null, audience text not null, body text not null, unique(space,id));
      create index if not exists cdrop_history on cdrop_messages(space,thread,seq);
      create table if not exists cdrop_mail(
        space text not null, recipient text not null, id text not null, seen integer not null default 0,
        primary key(space,recipient,id), foreign key(space,id) references cdrop_messages(space,id));
      create index if not exists cdrop_unread on cdrop_mail(space,recipient,seen,id);
    `);
  }

  list(): string[] {
    return this.#db.prepare('select agent from cdrop_agents where space=? order by agent').all(this.#space).map(r => String(r.agent));
  }

  onWake(listener: Wake) {
    this.#listeners.add(listener);
    return () => { this.#listeners.delete(listener); };
  }

  register(agent: string) {
    if (!agent) throw new Error('Missing agent');
    const db = this.#db, space = this.#space;
    db.prepare('insert or ignore into cdrop_agents values (?,?)').run(space, agent);
    const fields = 'm.id,m.thread,m.sender as "from",m.body as text';
    return {
      send: (input: Omit<Message, 'from'> & { to: string[] }) => {
        const { id, thread, text } = input;
        const to = [...new Set(input.to)].sort();
        if (!id || !thread || !text || !to.length || to.includes(agent)) throw new Error('Invalid message');
        const audience = JSON.stringify(to);
        db.exec('savepoint cdrop_send');
        let inserted;
        try {
          const registered = db.prepare('select 1 from cdrop_agents where space=? and agent=?');
          for (const target of to) if (!registered.get(space, target)) throw new Error('Unknown recipient');
          inserted = db.prepare(`insert into cdrop_messages(space,id,thread,sender,audience,body)
            values (?,?,?,?,?,?) on conflict(space,id) do nothing`).run(space,id,thread,agent,audience,text).changes;
          if (inserted) {
            const deliver = db.prepare('insert into cdrop_mail(space,recipient,id) values (?,?,?)');
            for (const target of to) deliver.run(space,target,id);
          } else if (!db.prepare(`select 1 from cdrop_messages where space=? and id=? and thread=? and sender=? and audience=? and body=?`)
              .get(space,id,thread,agent,audience,text)) throw new Error('Conflicting message ID');
          db.exec('release cdrop_send');
        } catch (error) {
          db.exec('rollback to cdrop_send; release cdrop_send');
          throw error;
        }
        // Hints only: the host may roll back its outer transaction or close before dispatch.
        if (inserted && this.#listeners.size) queueMicrotask(() => {
          if (!db.isOpen || !this.#listeners.size) return;
          const pending = db.prepare(`select 1 from cdrop_mail d join cdrop_messages m using(space,id)
            where d.space=? and d.recipient=? and d.id=? and d.seen=0 and m.thread=?`);
          for (const target of to) {
            if (!db.isOpen || !pending.get(space,target,id,thread)) continue;
            for (const wake of [...this.#listeners]) {
              try { wake(target,thread); } catch (error) { console.error('Context Drop wake failed', error); }
            }
          }
        });
        return Boolean(inserted);
      },
      pending(thread?: string): Message[] {
        return db.prepare(`select ${fields} from cdrop_mail d join cdrop_messages m using(space,id)
          where d.space=? and d.recipient=? and d.seen=0 and (? is null or m.thread=?) order by m.seq`)
          .all(space,agent,thread ?? null,thread ?? null) as unknown as Message[];
      },
      history(thread: string): Message[] {
        return db.prepare(`select ${fields} from cdrop_messages m where m.space=? and m.thread=? and
          (m.sender=? or exists(select 1 from cdrop_mail d where d.space=m.space and d.id=m.id and d.recipient=?)) order by m.seq`)
          .all(space,thread,agent,agent) as unknown as Message[];
      },
      ack(id: string) {
        db.prepare('update cdrop_mail set seen=1 where space=? and recipient=? and id=? and seen=0').run(space,agent,id);
      },
    };
  }
}
