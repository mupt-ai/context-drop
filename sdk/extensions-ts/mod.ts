// Context Drop TypeScript Extension SDK.
// Zero external dependencies; exposes a standard Fetch (Request) => Promise<Response> handler.

export * from "./types.ts"
export * from "./sign.ts"
export * from "./host.ts"

import { HostClient } from "./host.ts"
import {
  HEADER_HOST_TOKEN,
  HEADER_HOST_URL,
  HEADER_ORG,
  HEADER_SIGNATURE,
  HEADER_TIMESTAMP,
  verifyRequest,
} from "./sign.ts"
import type {
  CallRequest,
  CommandRequest,
  CommandResponse,
  ConnectRequest,
  ConnectResponse,
  FinishConnectRequest,
  Manifest,
  SendRequest,
  SendResult,
  SetupFormRequest,
  Summary,
  WebhookRequest,
  WebhookResponse,
} from "./types.ts"

export interface ExtensionContext {
  org: string
  host?: HostClient
  request: Request
}

export class ExtensionError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message)
    this.name = "ExtensionError"
  }
}

export interface HandlerOptions {
  secret?: string
  fetch?: typeof fetch
}

type SendHandler = (ctx: ExtensionContext, req: SendRequest) => Promise<SendResult> | SendResult
type CallHandler = (ctx: ExtensionContext, req: CallRequest) => Promise<unknown> | unknown
type CommandHandler = (ctx: ExtensionContext, req: CommandRequest) => Promise<CommandResponse> | CommandResponse
type SummaryHandler = (ctx: ExtensionContext, org: string) => Promise<Summary> | Summary
type DisconnectHandler = (ctx: ExtensionContext, org: string) => Promise<boolean> | boolean
type ConnectHandler = (ctx: ExtensionContext, req: ConnectRequest) => Promise<ConnectResponse> | ConnectResponse
type FinishConnectHandler = (ctx: ExtensionContext, req: FinishConnectRequest) => Promise<void> | void
type SetupFormHandler = (ctx: ExtensionContext, req: SetupFormRequest) => Promise<void> | void
type WebhookHandler = (ctx: ExtensionContext, req: WebhookRequest) => Promise<WebhookResponse> | WebhookResponse

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  })
}

function errorResponse(err: unknown): Response {
  if (err instanceof ExtensionError) {
    return jsonResponse(err.status, { error: { code: err.code, message: err.message } })
  }
  const msg = err instanceof Error ? err.message : String(err)
  return jsonResponse(422, { error: { code: "failed", message: msg } })
}

export class ExtensionBuilder {
  private sendFn?: SendHandler
  private callFns = new Map<string, CallHandler>()
  private commandFns = new Map<string, CommandHandler>()
  private summaryFn?: SummaryHandler
  private disconnectFn?: DisconnectHandler
  private connectFn?: ConnectHandler
  private finishConnectFn?: FinishConnectHandler
  private setupFormFn?: SetupFormHandler
  private webhookFns = new Map<string, WebhookHandler>()

  constructor(readonly manifest: Manifest) {}

  onSend(fn: SendHandler): this {
    this.sendFn = fn
    return this
  }

  onCall(method: string, fn: CallHandler): this {
    this.callFns.set(method, fn)
    return this
  }

  onCommand(path: string, fn: CommandHandler): this {
    this.commandFns.set(path.replace(/^\/+|\/+$/g, ""), fn)
    return this
  }

  onSummary(fn: SummaryHandler): this {
    this.summaryFn = fn
    return this
  }

  onDisconnect(fn: DisconnectHandler): this {
    this.disconnectFn = fn
    return this
  }

  onConnect(fn: ConnectHandler): this {
    this.connectFn = fn
    return this
  }

  onFinishConnect(fn: FinishConnectHandler): this {
    this.finishConnectFn = fn
    return this
  }

  onSetupForm(fn: SetupFormHandler): this {
    this.setupFormFn = fn
    return this
  }

  onWebhook(path: string, fn: WebhookHandler): this {
    this.webhookFns.set("/" + path.replace(/^\/+|\/+$/g, ""), fn)
    return this
  }

  handler(opts: HandlerOptions = {}): (req: Request) => Promise<Response> {
    return async (req: Request): Promise<Response> => {
      const url = new URL(req.url)
      const path = url.pathname

      if (req.method === "GET" && path === "/manifest") {
        return jsonResponse(200, this.manifest)
      }

      const rawBytes = new Uint8Array(await req.arrayBuffer())
      if (opts.secret) {
        const ok = await verifyRequest(
          opts.secret,
          req.method,
          path,
          rawBytes,
          req.headers.get(HEADER_TIMESTAMP),
          req.headers.get(HEADER_SIGNATURE),
        )
        if (!ok) {
          return jsonResponse(401, { error: { code: "unauthorized", message: "invalid or expired request signature" } })
        }
      }

      const hostURL = req.headers.get(HEADER_HOST_URL)
      const hostTok = req.headers.get(HEADER_HOST_TOKEN)
      const ctx: ExtensionContext = {
        org: req.headers.get(HEADER_ORG) ?? "",
        host: hostURL && hostTok ? new HostClient(hostURL, hostTok, opts.fetch) : undefined,
        request: req,
      }

      const parseBody = <T>(): T => {
        const text = new TextDecoder().decode(rawBytes).trim()
        return (text ? JSON.parse(text) : {}) as T
      }

      try {
        if (req.method === "POST" && path === "/send") {
          if (!this.sendFn) return jsonResponse(501, { error: { code: "unsupported", message: "send not implemented" } })
          const body = parseBody<SendRequest>()
          if (!ctx.org) ctx.org = body.org
          return jsonResponse(200, await this.sendFn(ctx, body))
        }

        if (req.method === "POST" && path.startsWith("/call/")) {
          const method = decodeURIComponent(path.slice("/call/".length))
          const fn = this.callFns.get(method)
          if (!fn) return jsonResponse(404, { error: { code: "unknown_method", message: `unknown method ${method}` } })
          const body = parseBody<CallRequest>()
          if (!ctx.org) ctx.org = body.org
          return jsonResponse(200, await fn(ctx, body))
        }

        if (req.method === "POST" && (path === "/command" || path.startsWith("/command/"))) {
          const body = parseBody<CommandRequest>()
          if (!ctx.org) ctx.org = body.org
          const key = (body.command ?? []).join("/") || path.replace(/^\/command\/?/, "")
          const fn = this.commandFns.get(key) ?? this.commandFns.get("*")
          if (!fn) return jsonResponse(404, { error: { code: "not_found", message: `unknown command ${key}` } })
          return jsonResponse(200, await fn(ctx, body))
        }

        if (req.method === "POST" && path === "/summary") {
          const body = parseBody<{ org: string }>()
          const org = body.org || ctx.org
          if (!this.summaryFn) {
            return jsonResponse(200, { name: this.manifest.name, title: this.manifest.title ?? this.manifest.name, connected: false })
          }
          return jsonResponse(200, await this.summaryFn(ctx, org))
        }

        if (req.method === "POST" && path === "/disconnect") {
          const body = parseBody<{ org: string }>()
          const org = body.org || ctx.org
          const was = this.disconnectFn ? await this.disconnectFn(ctx, org) : false
          return jsonResponse(200, { was_connected: was })
        }

        if (req.method === "POST" && path === "/connect") {
          if (!this.connectFn) return jsonResponse(200, { url: "", ok: false })
          return jsonResponse(200, await this.connectFn(ctx, parseBody<ConnectRequest>()))
        }

        if (req.method === "POST" && path === "/connect/finish") {
          if (!this.finishConnectFn) {
            return jsonResponse(501, { error: { code: "unsupported", message: "connect finish not implemented" } })
          }
          await this.finishConnectFn(ctx, parseBody<FinishConnectRequest>())
          return jsonResponse(200, { ok: true })
        }

        if (req.method === "POST" && path === "/setup") {
          if (!this.setupFormFn) {
            return jsonResponse(501, { error: { code: "unsupported", message: "form setup not implemented" } })
          }
          await this.setupFormFn(ctx, parseBody<SetupFormRequest>())
          return jsonResponse(200, { ok: true })
        }

        if (req.method === "POST" && path.startsWith("/webhook/")) {
          const body = parseBody<WebhookRequest>()
          const whPath = "/" + (body.path ?? "").replace(/^\/+|\/+$/g, "")
          const fn = this.webhookFns.get(whPath) ?? this.webhookFns.get("/*")
          if (!fn) return jsonResponse(404, { error: { code: "not_found", message: `unknown webhook ${whPath}` } })
          return jsonResponse(200, await fn(ctx, body))
        }

        return jsonResponse(404, { error: { code: "not_found", message: "unknown endpoint" } })
      } catch (err) {
        return errorResponse(err)
      }
    }
  }
}

export function defineExtension(manifest: Manifest): ExtensionBuilder {
  return new ExtensionBuilder(manifest)
}
