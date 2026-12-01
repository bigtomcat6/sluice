# cursor — draft-notimplemented

Status **UNAVAILABLE_CONTRACT/Core v1 for overlapping data plane** plus INTERNAL_RESEARCH_REQUIRED for auth/model/codec/license; live NOT_RUN.
[Common constraints](INDEX.md); inspected [C packages/cursor/index.mjs](https://github.com/magpie-community/plugins/blob/39de03001d399ed878bf074d67f4bcb581e56624/packages/cursor/index.mjs) lines 1–46, 2438–2487 and RPC/header symbols. Root MIT/package manifest inspected; local import `native-session.mjs` remains unread, so no whole-closure license audit. Copied notices/code/fixtures none.

- Auth source browser `https://cursor.com/loginDeepControl` PKCE, `/auth/poll`; API-key exchange is another mode. Exact query/token fields/client permission not settled; do not use Keychain/CLI status/store refresh.
- Data HTTP2 Connect POST `<authorized-agent>/agent.v1.AgentService/Run`; fallback agent source `https://agentn.global.api5.cursor.sh`. HTTP1 alternative **still overlaps** POST `https://api2.cursor.sh/agent.v1.AgentService/RunSSE` while sending `/aiserver.v1.BidiService/BidiAppend`. Bearer token, connect-protocol-version=1; RunSSE application/connect+proto, Append application/proto.
- Observed Append protobuf outer fields: 1 message hex string, 2 nested message with field1 run id, 3 append sequence. RunSSE initial frame contains field1 run id. This partial field evidence is not full Run/tool codec specification.
- History blobs SHA256-addressed; dynamic MCP tool calls/results continue Run. Reject server shell/file-read requests; source says they are not executed. Portable run/blob/tool ownership schema needs bounds/version review, not worker-memory reliance.
- Golden currently required **negative**: overlapping RunSSE/Append requested→typed unsupported, zero unauthorized send. This is not successful Cursor conformance. Real model/effort/tool/usage/terminal goldens still missing; no P3 HTTP1 loophole or TCP bridge.
- P6.6 planner must finish native-session/field/model/auth docs and legally serial alternative research, or submit a separate **UNAPPROVED** Core contract proposal. No implementation on this path. Official/issue checks, quota/pricing/live limits NOT_RUN; no retry or impersonation.
