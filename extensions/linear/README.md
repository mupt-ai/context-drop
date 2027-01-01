# Linear issue workflows

[Connect Linear](../README.md) and use `linear.status` to get the organization ID (`account`). Grant each method separately. Search and edit permissions cover all issues accessible to the installation, not just issues returned by one search.

1. Call `linear.search` with `{"account":"ORG_ID","query":"checkout timeout"}`. Use a nonblank query of at most 512 bytes. Each page contains up to 20 `issues` with `id`, `identifier`, `title` and `url`. If the response includes `cursor`, pass it with the same account and query for the next page.
2. Call `linear.details` with `{"account":"ORG_ID","target":"ISSUE_UUID"}` to review the description and up to 20 comments before editing. Use the issue `id`, not the display key such as `OPS-7`.
3. To edit, grant `linear.update_issue` only to trusted editors. The server must explicitly enable `EXT_LINEAR_ISSUE_UPDATES=true` (custom bundles use `linear.ModWithIssueUpdates` instead of `linear.Mod`). This uses the existing Linear read/write authorization. `linear.send` permits comments, not edits.

Example `linear.update_issue` input, replacing only the title:

```json
{
  "account": "ORG_ID",
  "target": "10000000-0000-4000-8000-000000000007",
  "confirm": true,
  "title": "Investigate checkout timeout"
}
```

Supply a nonblank `title` (up to 255 bytes), a `description` (up to 65536 bytes), or both. Omitted fields are unchanged. An empty description clears it. The editor checks the organization and exact lowercase issue UUID before writing and returns `{"id":"ISSUE_UUID"}` on success. This is not a conditional write: concurrent edits can be overwritten. If the result is uncertain, read the issue again before retrying.
