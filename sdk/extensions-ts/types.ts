// Context Drop Extension SDK types — matches Manifest API v1 (cli/internal/extensions/manifest.go).

export const MANIFEST_API_VERSION = "v1" as const

export type Feature =
  | "send"
  | "tools"
  | "capabilities"
  | "connect"
  | "item_connect"
  | "form"
  | "summary"
  | "disconnect"
  | "webhooks"
  | "background"
  | "source"
  | "front"
  | "address"
  | "overhear"
  | "limit"
  | "attachments"
  | "watch"
  | "icons"
  | "agent_icons"
  | "commands"

export type Need =
  | "deliver"
  | "ask"
  | "address"
  | "agent_name"
  | "approvals"
  | "entries"
  | "state"
  | "routing"

export type ToolAudience = "agents" | "persistent"

export interface TargetSpec {
  prefix?: string
  regex?: string
  example?: string
  description?: string
}

export interface SendWording {
  place?: string
  usage?: string
  target_hint?: string
  reply_hint?: string
  format?: string
}

export interface ToolSpec {
  name: string
  description: string
  input_schema?: Record<string, unknown>
  audience?: ToolAudience[]
  method?: string
  safe?: boolean
  default_denied?: boolean
  capability?: string
  requires_repos?: boolean
}

export interface CapabilitySpec {
  name: string
  description?: string
  methods?: string[]
  requires_owner?: boolean
}

export interface WebhookSpec {
  path: string
  methods?: string[]
  public?: boolean
  description?: string
}

export interface ArgSpec {
  name: string
  description?: string
  required?: boolean
  variadic?: boolean
}

export interface FlagSpec {
  name: string
  short?: string
  type?: "string" | "int" | "bool" | "string_slice"
  default?: string
  description?: string
  required?: boolean
  secret?: boolean
}

export interface CommandSpec {
  name: string
  use?: string
  short: string
  long?: string
  args?: ArgSpec[]
  flags?: FlagSpec[]
  subcommands?: CommandSpec[]
}

export interface Field {
  name: string
  label: string
  value?: string
  hint?: string
  secret?: boolean
}

export interface Fact {
  label: string
  value: string
}

export interface Summary {
  name?: string
  title: string
  connected: boolean
  detail?: string
  setup?: string
  connect?: boolean
  link?: string
  link_text?: string
  icon_app?: string
  setup_note?: string
  form?: Field[]
  form_note?: string
  form_link?: string
  facts?: Fact[]
  since?: string
  by?: string
}

export interface SummaryDescriptor {
  title?: string
  icon?: string
  setup?: string
  setup_note?: string
}

export interface ConnectDescriptor {
  kind?: "oauth" | "form" | "command" | "none"
  callback_path?: string
  form?: Field[]
  form_note?: string
  form_link?: string
  command?: string
}

export interface Manifest {
  name: string
  api_version: "v1"
  version: string
  title?: string
  description?: string
  targets?: TargetSpec[]
  send_wording?: SendWording
  features?: Feature[]
  tools?: ToolSpec[]
  capabilities?: CapabilitySpec[]
  commands?: CommandSpec[]
  webhooks?: WebhookSpec[]
  summary?: SummaryDescriptor
  connect?: ConnectDescriptor
  needs?: Need[]
  mod_types?: string
}

export interface RemoteCaller {
  org: string
  machine?: string
  mod?: string
  reply_to?: string
  can?: string[]
  origin_machine?: string
  origin_host?: string
}

export interface SendRequest {
  org: string
  caller: RemoteCaller
  target: string
  text: string
  from: string
  reply_to?: string
}

export interface SendResult {
  id: string
  via?: string
  ts?: string
}

export interface CallRequest {
  org: string
  caller: RemoteCaller
  input: Record<string, unknown>
}

export interface CommandRequest {
  org: string
  caller: RemoteCaller
  command: string[]
  args?: string[]
  flags?: Record<string, unknown>
  form_values?: Record<string, string>
  continuation?: string
  poll?: boolean
}

export type CommandStepKind = "text" | "table" | "json" | "link" | "open_and_wait" | "form"

export interface CommandStep {
  kind: CommandStepKind
  text?: string
  table?: { columns: string[]; rows: string[][] }
  json?: unknown
  url?: string
  label?: string
  open?: boolean
  continuation?: string
  poll_seconds?: number
  timeout_seconds?: number
  done?: boolean
  title?: string
  note?: string
  fields?: Field[]
}

export interface CommandResponse {
  steps: CommandStep[]
  done?: boolean
}

export interface ConnectRequest {
  org: string
  state: string
  redirect_url?: string
}

export interface ConnectResponse {
  url: string
  ok: boolean
}

export interface FinishConnectRequest {
  org: string
  by: string
  code: string
  state?: string
  query?: Record<string, string[]>
}

export interface SetupFormRequest {
  org: string
  by: string
  values: Record<string, string>
}

export interface WebhookRequest {
  org?: string
  method: string
  path: string
  query?: string
  headers?: Record<string, string[]>
  body_base64?: string
}

export interface WebhookResponse {
  status: number
  headers?: Record<string, string[]>
  body_base64?: string
}

export interface Entry {
  seq: number
  id: string
  data: string
}

export interface Watch {
  Message: string
  Conversation?: string
}
