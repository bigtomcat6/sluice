# google-vertex — draft-notimplemented

Status INTERNAL_RESEARCH_REQUIRED; live NOT_RUN. [Common provenance/limits](INDEX.md); M MIT, no copied algorithms/notices.
Read [vertex.go](https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/vertex.go), P175–193.

- G1: global origin `https://aiplatform.googleapis.com`; us/eu multi-region `https://aiplatform.<us|eu>.rep.googleapis.com`; regional `https://<region>-aiplatform.googleapis.com`. POST `/v1/projects/<project>/locations/<location>/publishers/google/models/<encoded-model>:generateContent`, or `:streamGenerateContent` with typed query `alt=sse`. Project/location belong to authorized account, never metadata-server discovery.
- Source partner model IDs containing `/` use OpenAI-compatible project endpoint, not Google model path. This needs independent model-family fixtures; not all Vertex models are G1.
- Auth is OAuth Bearer; source supports authorized_user refresh, service_account JWT and impersonation. For JWT source signs RS256/PKCS1v15, claims iss=service-account email, aud=Google token URL, scope=vertexScope, iat=now−10s, exp=iat+1h; POST token grant `urn:ietf:params:oauth:grant-type:jwt-bearer` with assertion. Source refresh/token storage is not this product's P5 contract.
- Golden proposal: project `test-project`, location `global`, P model `gemini-2.5-flash`; encoded G1 path above; reject another project/audience. Signature byte vector, exact scope declaration, partner path/header fields and JWT key validation remain P6.3 research. Core-only signing; no worker secret or automatic ADC/CLI/store reading.
- G1 tools/signatures/usage/terminal and model-specific effort need fixtures. P is static model evidence, not discovery; no portable state for full history proposed, auth tokens only P5. Official-doc/issue checks NOT_RUN; HTTP1/limits/quota/pricing unverified. No retry/region fallback. No new crypto capability silently approved.
