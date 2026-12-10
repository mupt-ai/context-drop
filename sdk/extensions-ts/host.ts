// HostClient calls the Context Drop org server's HTTP Host API (/v1/ext-host/*).

import type { Entry, Watch } from "./types.ts"

export class HostAPIError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message)
    this.name = "HostAPIError"
  }
}

export class HostClient {
  private readonly baseURL: string
  private readonly token: string
  private readonly fetchImpl: typeof fetch

  constructor(baseURL: string, token: string, fetchImpl: typeof fetch = fetch) {
    this.baseURL = baseURL.replace(/\/+$/, "")
    this.token = token
    this.fetchImpl = fetchImpl
  }

  private async post<T>(path: string, body: Record<string, unknown>): Promise<T> {
    const resp = await this.fetchImpl(`${this.baseURL}/v1/ext-host/${path.replace(/^\/+/, "")}`, {
      method: "POST",
      headers: {
        authorization: `Bearer ${this.token}`,
        "content-type": "application/json",
      },
      body: JSON.stringify(body),
    })
    const data = await resp.json().catch(() => ({}))
    if (!resp.ok) {
      const code = data?.error?.code ?? "failed"
      const msg = data?.error?.message ?? `Host API ${path} returned HTTP ${resp.status}`
      throw new HostAPIError(resp.status, code, msg)
    }
    return data as T
  }

  /** Deliver a message into an agent's session (requires need: "deliver"). */
  async deliver(org: string, agent: string, text: string, from: string, watch?: Watch): Promise<void> {
    await this.post("deliver", { org, agent, text, from, ...(watch ? { watch } : {}) })
  }

  /** Ask a copy of an agent a question without interrupting it (requires need: "ask"). */
  async ask(org: string, agent: string, question: string, from: string): Promise<string> {
    const res = await this.post<{ answer: string }>("ask", { org, agent, question, from })
    return res.answer
  }

  /** Resolve an agent address such as agent-ops to its full ID (requires need: "address"). */
  async address(org: string, address: string): Promise<string> {
    const res = await this.post<{ id: string }>("address", { org, address })
    return res.id
  }

  /** Look up an agent's human-readable name (requires need: "agent_name"). */
  async agentName(org: string, agent: string): Promise<string> {
    const res = await this.post<{ name: string }>("agent-name", { org, agent })
    return res.name
  }

  /** Check or initiate owner approval for a privileged action (requires need: "approvals"). */
  async checkApproval(params: {
    org: string
    machine: string
    action: string
    subject?: string
    what: string
    approvalHeader?: string
  }): Promise<boolean> {
    const res = await this.post<{ approved: boolean }>("approvals/check", {
      org: params.org,
      machine: params.machine,
      action: params.action,
      subject: params.subject,
      what: params.what,
      approval_header: params.approvalHeader,
    })
    return res.approved
  }

  /** Append an entry to the extension's per-org log (requires need: "entries"). */
  async appendEntry(org: string, entry: Entry, log = ""): Promise<void> {
    await this.post("entries/append", { org, log, seq: entry.seq, id: entry.id, data: entry.data })
  }

  /** Read log entries at or after seq `from` (requires need: "entries"). */
  async listEntries(org: string, from = 0, log = ""): Promise<Entry[]> {
    const res = await this.post<{ entries: Entry[] }>("entries/list", { org, log, from })
    return res.entries ?? []
  }

  /** Delete log entries before seq `before` (requires need: "entries"). */
  async trimEntries(org: string, before: number, log = ""): Promise<void> {
    await this.post("entries/trim", { org, log, before })
  }

  /** Read the extension's per-org state (requires need: "state"). */
  async getState<T = unknown>(org: string): Promise<{ found: boolean; data?: T }> {
    return await this.post<{ found: boolean; data?: T }>("state/get", { org })
  }

  /** Write the extension's per-org state (requires need: "state"). */
  async putState(org: string, data: unknown): Promise<void> {
    await this.post("state/put", { org, data })
  }

  /** Report whether an idempotency key has never been seen before (requires need: "state"). */
  async once(id: string): Promise<boolean> {
    const res = await this.post<{ first: boolean }>("once", { id })
    return res.first
  }

  /** Claim a unique external key (e.g. workspace ID) for org (requires need: "state"). */
  async claim(org: string, key: string): Promise<void> {
    await this.post("claim", { org, key })
  }

  /** Release a claimed key for org (requires need: "state"). */
  async release(org: string, key: string): Promise<void> {
    await this.post("release", { org, key })
  }
}
