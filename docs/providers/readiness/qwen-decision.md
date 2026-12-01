# qwen-decision — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Common constraints](INDEX.md); P619–624, M decide.go/decide_wire.go (links in [typesafe](typesafe.md)); MIT, copied notices none.
- System One POST `https://maas.qianwenaiapi.com/compatible-mode/v1/systemone`, Qwen AI platform paygo key; not DashScope or Bailian workspace. JSON model=`decision-model-preview`, state/questions; response answers choice/score. Follow-up gateway postDecide→p.Sign(Chat) trace establishes H Bearer key, no default query; independent account permission remains required.
- Golden model=decision-model-preview, state.message=ping, target choice a/b; result a must map to candidate a only. Exact auth header, effort-score mapping and candidate/effort joint constraints still P6.5 research; do not invent server `candidate_id` field.
- No streaming/tools or portable state proposed for decision operation. One send, consent/deadline/size and candidate bounds identical to typesafe; no retry, fixed target only explicitly configured. Usage/error/HTTP1 and discovery/quota/pricing remain unverified.
- Official `https://www.qianwenai.com/models/decision-model-preview` and public issue checks NOT_RUN. This source has an exact candidate protocol, but not an accepted complete child contract.
