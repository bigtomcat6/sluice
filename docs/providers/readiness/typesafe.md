# typesafe — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Rules/license](INDEX.md), P588–593; MIT, copied notices none.
Read [decide.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/decide.go), [decide_wire.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/decide_wire.go), gateway/decide.go jevBody.

- Exact candidate protocol **System One**, not Chat: POST `https://api.typesafe.ai/v1/systemone`; JSON model/state/questions, no query. Reference default model `jev-latest`; follow-up gateway/decide.go postDecide and provider/decide.go AskSystemOne trace p.Sign(Chat), which applies H **Bearer API key**. This is observed source auth, not proof of current vendor permission.
- Source choice question: `{"type":"choice","instructions":"choose","criteria":{"a":null,"b":null}}`; state includes message; response answers.<question>.choice with confidence/probabilities. Effort source uses score question/criteria array, **not** approved candidate_id/effort response verbatim.
- Proposed golden model=jev-latest, state.message=ping, question target choice a/b; result choice=a must map only to saved candidate a. Exact score→allowed-effort mapping and single-call joint candidate/effort validity need P6.5 planner decision/goldens; do not copy source multi-call classifier behavior.
- 32 candidates/8 efforts/32KiB context/64KiB request/8KiB response/5s, consent before send, no retry; no streaming/tools intended for decision operation. Usage/unknown fields/error envelope still needs fixture. No portable conversation state or automatic route change.
- Official/issue checks NOT_RUN; HTTP1/auth/discovery/quota/prices/limits unverified. Owner P6.5; zero implementation-ready claim.
