# Changelog

## [2.125.0](https://github.com/thaynes43/dev-env/compare/v2.124.0...v2.125.0) (2027-01-01)


### Features

* **agentd:** warn a session before its /tmp fills (OP251) ([#1473](https://github.com/thaynes43/dev-env/issues/1473)) ([42969d7](https://github.com/thaynes43/dev-env/commit/42969d7f3038b0e5256572f6495fd79dd5e6bd04))
* **asks:** close open requests of agents that have ended (OP1612) ([#1464](https://github.com/thaynes43/dev-env/issues/1464)) ([e096640](https://github.com/thaynes43/dev-env/commit/e0966404ecf4fe8fb023398e59a520a6bb5f2d1c))
* **keeper:** tell Tom about every new approval phone, off by default (OP219) ([#1446](https://github.com/thaynes43/dev-env/issues/1446)) ([0f93b53](https://github.com/thaynes43/dev-env/commit/0f93b536384027f3ad63c65c0627c9d6267b1335))
* **keeper:** the Ask push can open the phone approval page, off by default (OP219) ([#1452](https://github.com/thaynes43/dev-env/issues/1452)) ([0bdd1ab](https://github.com/thaynes43/dev-env/commit/0bdd1ab8c6776357376e62f77ddacfdd4a5e4936))
* **operator:** a narrow account for phone approvals, off by default (OP219) ([#1439](https://github.com/thaynes43/dev-env/issues/1439)) ([74fb189](https://github.com/thaynes43/dev-env/commit/74fb1899480842bcecad5aa910ca1526c97d3d66))
* **portal:** a public mode for phone approvals, off by default (OP219) ([#1454](https://github.com/thaynes43/dev-env/issues/1454)) ([2058dcb](https://github.com/thaynes43/dev-env/commit/2058dcbce1507d9abb8ff8bd927d005250cf9e18))
* **portal:** approval app with its own push, off by default (OP219) ([#1466](https://github.com/thaynes43/dev-env/issues/1466)) ([ba4a1d8](https://github.com/thaynes43/dev-env/commit/ba4a1d8647a1062af34bfaf2de1f503914ed2e8d))
* **portal:** approve with one tap, and a finished request gives way to new ones (OP219) ([#1462](https://github.com/thaynes43/dev-env/issues/1462)) ([46a2dd5](https://github.com/thaynes43/dev-env/commit/46a2dd556e8ecee3e259510ae32ecad30a62e66c))
* **portal:** private phone approvals with Face ID, off by default (OP219) ([#1438](https://github.com/thaynes43/dev-env/issues/1438)) ([4f608fe](https://github.com/thaynes43/dev-env/commit/4f608fe1c563b0b56b6ca708ece05fc18e85f8b1))


### Bug Fixes

* **agentd:** name a pre-made folder that blocks a task's first start (OP1596) ([#1437](https://github.com/thaynes43/dev-env/issues/1437)) ([23fad1b](https://github.com/thaynes43/dev-env/commit/23fad1b5589f2cc15851d75b1da4856334ecd205))
* **broker:** report the Authentik, postgres16 and Cloudflare DNS pods as protected exec targets (OP1599) ([#1458](https://github.com/thaynes43/dev-env/issues/1458)) ([3ddf930](https://github.com/thaynes43/dev-env/commit/3ddf93065da6a245cc5304e907145c9bed94ad04))
* **broker:** report the Cloudflare tunnel pods as protected exec targets (OP1599) ([#1455](https://github.com/thaynes43/dev-env/issues/1455)) ([cf80bfa](https://github.com/thaynes43/dev-env/commit/cf80bfa701b27f8fd63e5a6abe00917c51e52b89))
* **portal:** a removed phone stays removed whatever happens to the database (OP219) ([#1447](https://github.com/thaynes43/dev-env/issues/1447)) ([ec38ad8](https://github.com/thaynes43/dev-env/commit/ec38ad8e878e7528d0bc10eb921fef8aac76f094))
* **portal:** open the one-request page from the Ask push link (OP219) ([#1459](https://github.com/thaynes43/dev-env/issues/1459)) ([7fcb975](https://github.com/thaynes43/dev-env/commit/7fcb975f3ec5979457acbd44f74dcac462df587b))

## [2.124.0](https://github.com/thaynes43/dev-env/compare/v2.123.0...v2.124.0) (2026-12-30)


### Features

* **frontdoor:** give Claude Duet its own OAuth connection to dev-env (OP1582) ([#1433](https://github.com/thaynes43/dev-env/issues/1433)) ([a2d4a05](https://github.com/thaynes43/dev-env/commit/a2d4a05cc8ebbff661b4118ca2e3ff4c34951f7a))


### Bug Fixes

* **agent-run:** small texts and one missing test after the title switch (OP1583) ([#1425](https://github.com/thaynes43/dev-env/issues/1425)) ([4f9c3f6](https://github.com/thaynes43/dev-env/commit/4f9c3f604d3f363bbff1e250c5a368ada94e2dac))

## [2.123.0](https://github.com/thaynes43/dev-env/compare/v2.122.0...v2.123.0) (2026-12-30)


### Features

* **portal:** one-request decision page for phones (OP219) ([e8b5297](https://github.com/thaynes43/dev-env/commit/e8b5297a83b6fc19b7c0f54fbf0d9f616118b9f6))


### Bug Fixes

* **codex:** default chat titles only behind a switch, off by default (OP1583, OP1502) ([#1423](https://github.com/thaynes43/dev-env/issues/1423)) ([41c7778](https://github.com/thaynes43/dev-env/commit/41c777875ac0fbe83481ce74fd154e4c8bd8d8f6))

## [2.122.0](https://github.com/thaynes43/dev-env/compare/v2.121.0...v2.122.0) (2026-12-29)


### Features

* **sessions:** show the memory, CPU and HOME a session really has and uses (OP1547) ([#1388](https://github.com/thaynes43/dev-env/issues/1388)) ([6951e6c](https://github.com/thaynes43/dev-env/commit/6951e6cd0233f00bed99166d44886f77fbf60d33))


### Bug Fixes

* **agentd:** hold new prompts and subagents while the Claude login changes (OP1583) ([#1389](https://github.com/thaynes43/dev-env/issues/1389)) ([e4ffced](https://github.com/thaynes43/dev-env/commit/e4ffcede7b4eb3280a673ba5d6c7f917cae84abb))
* **agentd:** know the journal file that Codex can leave behind (OP622) ([#1408](https://github.com/thaynes43/dev-env/issues/1408)) ([2bc8c5a](https://github.com/thaynes43/dev-env/commit/2bc8c5a950016aa3017b86c66dc24b63cd004b94))
* **deps:** update k8s.io/utils digest to df350c7 ([#1281](https://github.com/thaynes43/dev-env/issues/1281)) ([b352204](https://github.com/thaynes43/dev-env/commit/b3522043eb806cb26228172de3c0876103ddccdc))
* **deps:** update module github.com/jackc/pgx/v5 to v5.14.1 ([#1373](https://github.com/thaynes43/dev-env/issues/1373)) ([301e110](https://github.com/thaynes43/dev-env/commit/301e110444609bbb02598664408daa03ad71600b))
* **portal:** lead a slow or failed sign-in back to the same Ask (OP219) ([8ea485b](https://github.com/thaynes43/dev-env/commit/8ea485b916f7fbfd3e759440efe131ac9f236aed))
* **sessions:** keep Claude login diagnostics from restricted callers (OP1547) ([#1404](https://github.com/thaynes43/dev-env/issues/1404)) ([2a6dd17](https://github.com/thaynes43/dev-env/commit/2a6dd1738036df6738c10b658b17a3ab0ad76be6))
* **sessions:** keep session resource values from restricted callers and hold thread titles behind a flag (OP1547) ([#1391](https://github.com/thaynes43/dev-env/issues/1391)) ([1ae6ada](https://github.com/thaynes43/dev-env/commit/1ae6adaa8ba76ce6506d94abebbfa53ac44ceacc))

## [2.121.0](https://github.com/thaynes43/dev-env/compare/v2.120.0...v2.121.0) (2026-12-25)


### Features

* **codex:** task titles for native threads, set at launch or by exact thread ID (OP1502) ([#1369](https://github.com/thaynes43/dev-env/issues/1369)) ([98a385a](https://github.com/thaynes43/dev-env/commit/98a385a6785564985378cf9c153ef5c5d9ae1868))

## [2.120.0](https://github.com/thaynes43/dev-env/compare/v2.119.1...v2.120.0) (2026-12-25)


### Features

* **auth:** show Claude login changes in session status ([#1370](https://github.com/thaynes43/dev-env/issues/1370)) ([4151892](https://github.com/thaynes43/dev-env/commit/4151892115b6950a8898cb7b94924f596655f5e5))


### Bug Fixes

* **agentd:** record Claude subagent interruptions ([#1367](https://github.com/thaynes43/dev-env/issues/1367)) ([cb2aca0](https://github.com/thaynes43/dev-env/commit/cb2aca02da356066e420a97613023fdee6930765))
* **deps:** update module github.com/jackc/pgx/v5 to v5.14.0 ([#1371](https://github.com/thaynes43/dev-env/issues/1371)) ([e5067c3](https://github.com/thaynes43/dev-env/commit/e5067c36f127e1944eee42f6e8733e83554b094e))

## [2.119.1](https://github.com/thaynes43/dev-env/compare/v2.119.0...v2.119.1) (2026-12-25)


### Bug Fixes

* **agentd:** hold Claude between tool batches during login refresh ([#1365](https://github.com/thaynes43/dev-env/issues/1365)) ([21d4a0d](https://github.com/thaynes43/dev-env/commit/21d4a0d560c168ee178f7781ecba2a075a653fe7))
* **agentd:** wake Claude after a renewed login ([#1363](https://github.com/thaynes43/dev-env/issues/1363)) ([96416cc](https://github.com/thaynes43/dev-env/commit/96416cc8a862f44f060f2dc131248194bb6741d9))

## [2.119.0](https://github.com/thaynes43/dev-env/compare/v2.118.0...v2.119.0) (2026-12-24)


### Features

* **agentd:** add an opt-in session memory guard ([#1351](https://github.com/thaynes43/dev-env/issues/1351)) ([7f31bd7](https://github.com/thaynes43/dev-env/commit/7f31bd7fd40d1bbfa2e1df1964f3e86fba48de74))
* **sessions:** allow bounded resource choices at create ([#1350](https://github.com/thaynes43/dev-env/issues/1350)) ([2d334fd](https://github.com/thaynes43/dev-env/commit/2d334fd08a1c4453ca2c536f1a82581644006798))
* **sessions:** bound suspended resource and HOME resizes ([#1360](https://github.com/thaynes43/dev-env/issues/1360)) ([e0dfaa2](https://github.com/thaynes43/dev-env/commit/e0dfaa21c458680440da03e7fcd8c4a1ada5267b))


### Bug Fixes

* **agentd:** retry memory guard confirmation after one timeout ([#1353](https://github.com/thaynes43/dev-env/issues/1353)) ([a9072b1](https://github.com/thaynes43/dev-env/commit/a9072b11964e1158e99ce3e306c8f5b391213070))

## [2.118.0](https://github.com/thaynes43/dev-env/compare/v2.117.0...v2.118.0) (2026-12-24)


### Features

* **agent-run:** choose the size of a Claude coordinator ([#1343](https://github.com/thaynes43/dev-env/issues/1343)) ([53a2bf5](https://github.com/thaynes43/dev-env/commit/53a2bf5be0e7321183b2aeee21adf8e587cdce74))
* **operator:** resize suspended sessions ([#1347](https://github.com/thaynes43/dev-env/issues/1347)) ([65e280b](https://github.com/thaynes43/dev-env/commit/65e280bb445cbd808d6cc96a7f7537809d64d987))

## [2.117.0](https://github.com/thaynes43/dev-env/compare/v2.116.1...v2.117.0) (2026-12-22)


### Features

* support Claude Opus 5.6 and Sonnet 5.6 (OP1357) ([#1340](https://github.com/thaynes43/dev-env/issues/1340)) ([ffcb52f](https://github.com/thaynes43/dev-env/commit/ffcb52f7167629e43f39c23d81dd9e9c587d2319))


### Bug Fixes

* **deps:** update module golang.org/x/crypto to v0.62.0 ([#1331](https://github.com/thaynes43/dev-env/issues/1331)) ([ca51c6c](https://github.com/thaynes43/dev-env/commit/ca51c6cdb7b781645df9266fda2ac750a4a8b4c2))
* **deps:** update module k8s.io/streaming to v0.38.0 ([#1291](https://github.com/thaynes43/dev-env/issues/1291)) ([ba52dbe](https://github.com/thaynes43/dev-env/commit/ba52dbe76830b950c0a9c57fa168df35f6fb5b73))
* **keeper:** record Codex refresh outcomes (OP1154) ([#1328](https://github.com/thaynes43/dev-env/issues/1328)) ([019ed33](https://github.com/thaynes43/dev-env/commit/019ed333808bbf6fd0c13575d2ac210cf9c6b6a7))

## [2.116.1](https://github.com/thaynes43/dev-env/compare/v2.116.0...v2.116.1) (2026-12-13)


### Bug Fixes

* **operator:** integrated review fixes and the 2.116.0 recovery floor (DESIGN-068 slice E, OP877) ([#1324](https://github.com/thaynes43/dev-env/issues/1324)) ([5d71a18](https://github.com/thaynes43/dev-env/commit/5d71a181f7bae584a1b3fc725b96046ac9bc5426))
* **operator:** plain recovery wording and the Q-068 rulings (DESIGN-068 slice E, OP877) ([#1326](https://github.com/thaynes43/dev-env/issues/1326)) ([83cea58](https://github.com/thaynes43/dev-env/commit/83cea584c3afd76a52985a60342156aa72e566e7))

## [2.116.0](https://github.com/thaynes43/dev-env/compare/v2.115.0...v2.116.0) (2026-12-13)


### Features

* **agent-run:** read-only launch readiness preflight and a pinned Codex catalog check (OP831) ([#1309](https://github.com/thaynes43/dev-env/issues/1309)) ([081c082](https://github.com/thaynes43/dev-env/commit/081c08292a92ab742b943a083317512e7b229a1d))
* **codex:** explicit effort choice on the guarded coordinator route (OP1089) ([#1314](https://github.com/thaynes43/dev-env/issues/1314)) ([2745f6d](https://github.com/thaynes43/dev-env/commit/2745f6d1bb407ed0c47bc0bc02d4305ee343c1a1))
* **operator:** refused-stop manual recovery and recovery holds, inactive (DESIGN-068 slice C, OP877) ([#1321](https://github.com/thaynes43/dev-env/issues/1321)) ([2b9a2dc](https://github.com/thaynes43/dev-env/commit/2b9a2dc478a8cb91699a38838d043909b675acb3))
* **operator:** refused-stop phone wording and proof preparation, inactive (DESIGN-068 slice D, OP877) ([#1323](https://github.com/thaynes43/dev-env/issues/1323)) ([04eee56](https://github.com/thaynes43/dev-env/commit/04eee5618aabf9b0f078b345e23a08233cc9bc87))
* **operator:** refused-stop recovery operation records and bound stop path, inactive (DESIGN-068 slice B1, OP877) ([#1317](https://github.com/thaynes43/dev-env/issues/1317)) ([f24dfdc](https://github.com/thaynes43/dev-env/commit/f24dfdcb339294b9c5154b541478490dedd5d0f9))
* **operator:** refused-stop recovery protocol and schema, inert (DESIGN-068 slice A, OP877) ([#1313](https://github.com/thaynes43/dev-env/issues/1313)) ([0eebcbd](https://github.com/thaynes43/dev-env/commit/0eebcbda0b940a535c455bb2833116ebb5a9f35e))
* **operator:** refused-stop removal, completion and pod loss, inactive (DESIGN-068 slice B2, OP877) ([#1319](https://github.com/thaynes43/dev-env/issues/1319)) ([62f20d4](https://github.com/thaynes43/dev-env/commit/62f20d42e9ae48152ef5e9b7e7f977ec2f26d3d4))


### Bug Fixes

* **codex:** explicit per-model effort allowlist on the coordinator route (OP1089) ([#1316](https://github.com/thaynes43/dev-env/issues/1316)) ([d8fd0b4](https://github.com/thaynes43/dev-env/commit/d8fd0b4f133b524e5023c4e603cad27c3c35d7e6))

## [2.115.0](https://github.com/thaynes43/dev-env/compare/v2.114.0...v2.115.0) (2026-12-13)


### Features

* **codex:** gpt-6.3-astra at high effort on the guarded coordinator route (OP1088) ([#1303](https://github.com/thaynes43/dev-env/issues/1303)) ([5634fbc](https://github.com/thaynes43/dev-env/commit/5634fbc6ae3a84baa4ed73b1cc0b181adce437c9))

## [2.114.0](https://github.com/thaynes43/dev-env/compare/v2.113.0...v2.114.0) (2026-12-13)


### Features

* **agent-run:** warn before creating a lead that cannot dispatch (OP831) ([#1276](https://github.com/thaynes43/dev-env/issues/1276)) ([f20eb8a](https://github.com/thaynes43/dev-env/commit/f20eb8aad01b45aeb3dbff6297df42715fd4af5d))
* **codex:** Codex client 0.177.3 in the agent image and explicit gpt-6.3-astra admission (OP1088) ([#1298](https://github.com/thaynes43/dev-env/issues/1298)) ([e1d1c8d](https://github.com/thaynes43/dev-env/commit/e1d1c8d0987fbcdce8c32208d3fa7dd4b341e274))
* **frontdoor:** MCP catalog, operating rules and work-item handoff resources, and a retired-session dry run (OP528) ([#1256](https://github.com/thaynes43/dev-env/issues/1256)) ([941e448](https://github.com/thaynes43/dev-env/commit/941e4485e24448bb601dd60eaf8473cadfe09f00))
* **grants:** pod-exec grants, a time-limited shell in one named pod approved by Tom (OP945) ([#1253](https://github.com/thaynes43/dev-env/issues/1253)) ([b113a50](https://github.com/thaynes43/dev-env/commit/b113a5051c0dcd5cf38393f0d69134564033fae4))
* **keeper:** early recovery from a revoked Claude access token, off by default (DESIGN-069 slice 6, OP938) ([#1238](https://github.com/thaynes43/dev-env/issues/1238)) ([c2908cb](https://github.com/thaynes43/dev-env/commit/c2908cb4f9bbd42c28417f74bbd64486879a1979))


### Bug Fixes

* **deps:** update kubernetes monorepo to v0.37.3 ([#1272](https://github.com/thaynes43/dev-env/issues/1272)) ([54aa52b](https://github.com/thaynes43/dev-env/commit/54aa52bba04bf6183087c3bbda7f80bce544895d))
* **deps:** update kubernetes monorepo to v0.37.4 ([#1290](https://github.com/thaynes43/dev-env/issues/1290)) ([ddfc80b](https://github.com/thaynes43/dev-env/commit/ddfc80b1ff7c77c0b7848cab70d7e38d174fe42d))
* **deps:** update module github.com/coreos/go-oidc/v3 to v3.22.0 ([#1283](https://github.com/thaynes43/dev-env/issues/1283)) ([bdd95ea](https://github.com/thaynes43/dev-env/commit/bdd95ea82fb456d470848ad61601ea6ec872ec89))
* **deps:** update module golang.org/x/crypto to v0.60.0 ([#1284](https://github.com/thaynes43/dev-env/issues/1284)) ([f815a7d](https://github.com/thaynes43/dev-env/commit/f815a7d7d9e62a805fa6233ffdcf73ae8273e1f1))
* **deps:** update module golang.org/x/crypto to v0.61.0 ([#1293](https://github.com/thaynes43/dev-env/issues/1293)) ([6728b2c](https://github.com/thaynes43/dev-env/commit/6728b2c80e0b9949b1411ca63f46fd1a364572e4))
* **deps:** update module golang.org/x/net to v0.64.0 ([#1288](https://github.com/thaynes43/dev-env/issues/1288)) ([2d9fd05](https://github.com/thaynes43/dev-env/commit/2d9fd05548856a69f4bc61ee5192070faf2a82ea))
* **deps:** update module golang.org/x/sys to v0.51.0 ([#1295](https://github.com/thaynes43/dev-env/issues/1295)) ([8c184cd](https://github.com/thaynes43/dev-env/commit/8c184cd69caf7ec308fafc7eeb7ece1e551b9de8))
* **deps:** update module golang.org/x/text to v0.45.0 ([#1296](https://github.com/thaynes43/dev-env/issues/1296)) ([3f52373](https://github.com/thaynes43/dev-env/commit/3f5237327e6839b3ae6fcd54a4fcd0fc0359e4c7))
* **keeper:** login notices point to the standby agent, not a shell command (OP1009) ([#1285](https://github.com/thaynes43/dev-env/issues/1285)) ([965636d](https://github.com/thaynes43/dev-env/commit/965636de8591e63f290af607a22266adc376b510))
* **keeper:** slice 6 enablement prep, coalesced diagnostic classes, closing probe kept, guard tests (DESIGN-069, OP939) ([#1241](https://github.com/thaynes43/dev-env/issues/1241)) ([5deb7fd](https://github.com/thaynes43/dev-env/commit/5deb7fd5dddd113321192c503761eaef73773015))
* **portal:** return to the selected Ask after sign-in (OP945) ([#1266](https://github.com/thaynes43/dev-env/issues/1266)) ([ce5a6eb](https://github.com/thaynes43/dev-env/commit/ce5a6eb91db2501b00f0daa95d09be8e2ab30f9f))

## [2.113.0](https://github.com/thaynes43/dev-env/compare/v2.112.0...v2.113.0) (2026-11-19)


### Features

* **agentd:** per-generation Claude auth history (DESIGN-069 slice 1, OP930) ([#1233](https://github.com/thaynes43/dev-env/issues/1233)) ([05a6b84](https://github.com/thaynes43/dev-env/commit/05a6b8479daf09642ba00755fd722a0651b766a5))
* **agentsession:** bounded Claude auth history in status and an opt-in show view (DESIGN-069 slice 2, OP937) ([#1236](https://github.com/thaynes43/dev-env/issues/1236)) ([a73467c](https://github.com/thaynes43/dev-env/commit/a73467cdbeb86ca60d3a56ba0f08389a47149b0f))
* **keeper:** record Claude refresh provenance in a new journal key (DESIGN-069 slice 3, OP931) ([#1230](https://github.com/thaynes43/dev-env/issues/1230)) ([9b40c55](https://github.com/thaynes43/dev-env/commit/9b40c55145b963c7c9f7c19000d9ca623ed6bcce))


### Bug Fixes

* **codexhostpool:** close capacity review findings, round 2 (OP922) ([#1234](https://github.com/thaynes43/dev-env/issues/1234)) ([675396a](https://github.com/thaynes43/dev-env/commit/675396a747841b22ea677189eb6fa779fddf52ab))

## [2.112.0](https://github.com/thaynes43/dev-env/compare/v2.111.0...v2.112.0) (2026-11-18)


### Features

* **agentrun:** coordinator wait, the parent-owned wake adapter (DESIGN-067 slice c2, OP858) ([#1222](https://github.com/thaynes43/dev-env/issues/1222)) ([9179203](https://github.com/thaynes43/dev-env/commit/9179203bb06357d62462a75ab67fc8ba65c3a139))
* **codex:** admit explicitly requested GPT-6.2 models (OP921) ([#1219](https://github.com/thaynes43/dev-env/issues/1219)) ([e913a49](https://github.com/thaynes43/dev-env/commit/e913a490dcf328adaa62cfc2dde5a4e717280ec9))
* **codex:** Codex client 0.169.1 in the agent image, retained 0.160.1 hosts start (OP921) ([#1223](https://github.com/thaynes43/dev-env/issues/1223)) ([298841e](https://github.com/thaynes43/dev-env/commit/298841e61d05e60ff281eed988874e51910a0690))
* **keeper:** the raise notices and their signing key wait for a switch, off by default (OP919) ([#1216](https://github.com/thaynes43/dev-env/issues/1216)) ([adce101](https://github.com/thaynes43/dev-env/commit/adce1019344a62ebdb65ade85927410e241776c2))


### Bug Fixes

* **broker:** no Ask read on a denial while grant Asks are off (OP918) ([#1208](https://github.com/thaynes43/dev-env/issues/1208)) ([4f3ef3d](https://github.com/thaynes43/dev-env/commit/4f3ef3d9bf02ec9b9f4172b06345751d15389be2))

## [2.111.0](https://github.com/thaynes43/dev-env/compare/v2.110.0...v2.111.0) (2026-11-18)


### Features

* **agentd:** a summoned remote session gets its brief at its first launch and reports whether it was launched (DESIGN-064 6.10, OP795) ([#1179](https://github.com/thaynes43/dev-env/issues/1179)) ([e0ce995](https://github.com/thaynes43/dev-env/commit/e0ce9958fb1e5395d960765c04a068209bb42ca6))
* **keeper:** page escalation-started with the verified link, or say why there is none (DESIGN-064 6.8, OP796) ([#1177](https://github.com/thaynes43/dev-env/issues/1177)) ([82698a3](https://github.com/thaynes43/dev-env/commit/82698a325eda8f63f86389535eebe808417e9595))
* **keeper:** the escalation-started page says the brief's delivery state (DESIGN-064 6.8, OP796) ([#1204](https://github.com/thaynes43/dev-env/issues/1204)) ([96431e9](https://github.com/thaynes43/dev-env/commit/96431e9ab6dd34c549529a7f3e7eb7f901202717))
* **operator:** a filing still Pending after 24 hours is Abandoned, and a reap waits for its filing (DESIGN-064 6.6, OP802) ([#1172](https://github.com/thaynes43/dev-env/issues/1172)) ([acd8996](https://github.com/thaynes43/dev-env/commit/acd899624e4567d11e43fcc6de8c65d1c0b2a97b))


### Bug Fixes

* **deps:** update module golang.org/x/net to v0.63.0 ([#1201](https://github.com/thaynes43/dev-env/issues/1201)) ([5168800](https://github.com/thaynes43/dev-env/commit/5168800d19a0c8bee6ae1582d9049fcb70d6d762))
* **deps:** update module sigs.k8s.io/controller-runtime to v0.25.3 ([#1190](https://github.com/thaynes43/dev-env/issues/1190)) ([4a1385d](https://github.com/thaynes43/dev-env/commit/4a1385df18e9b73298509fc60c67f48ffd476445))

## [2.110.0](https://github.com/thaynes43/dev-env/compare/v2.109.0...v2.110.0) (2026-11-17)


### Features

* **agent-run:** show a remote escalation's registration settlement (DESIGN-064 6.10, OP797) ([#1152](https://github.com/thaynes43/dev-env/issues/1152)) ([bda614f](https://github.com/thaynes43/dev-env/commit/bda614f53c662f7171ef981cf778fe13ce6200ea))
* **agentd:** a summoned task checks its model before it starts and falls back once (DESIGN-064 6.9, OP791) ([#1120](https://github.com/thaynes43/dev-env/issues/1120)) ([c55f894](https://github.com/thaynes43/dev-env/commit/c55f894b7c7743c13ee39e1fd3c7c1925991245a))
* **agentd:** quiesce a named Codex host's writers before rescue (DESIGN-067 slice c1, OP858) ([#1171](https://github.com/thaynes43/dev-env/issues/1171)) ([6f0eb63](https://github.com/thaynes43/dev-env/commit/6f0eb638227431138a1c58074e747d97671661e9))
* **api:** a summoned session's close record cannot be rewritten once set (DESIGN-064 5.9, OP798) ([#1150](https://github.com/thaynes43/dev-env/issues/1150)) ([bb7209f](https://github.com/thaynes43/dev-env/commit/bb7209f854e7d5a563943dc635b723dfb1fbe026))
* **codex:** thread and pool fences for the named coordinator host (DESIGN-067 slice b, OP858) ([#1165](https://github.com/thaynes43/dev-env/issues/1165)) ([16921a3](https://github.com/thaynes43/dev-env/commit/16921a30c4a9da4d736ce29a9937fcbe7fc9d070))
* **keeper:** one overflow page per caller per hour when urgent creates are refused (DESIGN-064 6.8, OP793) ([#1130](https://github.com/thaynes43/dev-env/issues/1130)) ([37fe1e3](https://github.com/thaynes43/dev-env/commit/37fe1e3f113927e6298c5f7c6d96127550fc58fb))
* **keeper:** one quiet daily digest of the summoned outcomes that did not page (DESIGN-064 6.8, OP792) ([#1126](https://github.com/thaynes43/dev-env/issues/1126)) ([3fe6774](https://github.com/thaynes43/dev-env/commit/3fe677412789e3d62e78ad00ca8a5a05ad0c5101))
* **operator:** no Codex host on the workbench account unless the operator names it, off by default (DESIGN-067 slice a, OP858) ([#1156](https://github.com/thaynes43/dev-env/issues/1156)) ([308e442](https://github.com/thaynes43/dev-env/commit/308e442ab70f12424a1c73fac9bdec15f9260275))
* **operator:** the leader files one escalation for a Pending remediation, replay-safe (DESIGN-064 6.6, OP801) ([#1158](https://github.com/thaynes43/dev-env/issues/1158)) ([dc82483](https://github.com/thaynes43/dev-env/commit/dc824832d8cfd1a96fc5dc5c65622ad5ebe2ec37))
* **operator:** the leader settles a remote escalation's registration and records escalation-started (DESIGN-064 6.10, OP794) ([#1132](https://github.com/thaynes43/dev-env/issues/1132)) ([4f1c411](https://github.com/thaynes43/dev-env/commit/4f1c4114e094087ac879aa2b2424f408df28a495))
* **raise:** the record, routes, notice and start-sessions exemption for raising a session, off by default (DESIGN-066 slice a, OP830) ([#1145](https://github.com/thaynes43/dev-env/issues/1145)) ([2957518](https://github.com/thaynes43/dev-env/commit/29575187b733f5b2fa27fd3349787013edc0f621))


### Bug Fixes

* **api:** an empty session list is an empty array, not null (OP805) ([#1168](https://github.com/thaynes43/dev-env/issues/1168)) ([1d7eb94](https://github.com/thaynes43/dev-env/commit/1d7eb9484ebf0cd265875ccb86a0c7c2ebf5c880))
* **apiserver:** a session nobody renamed keeps its old view, so older strict readers still read it (OP787) ([#1137](https://github.com/thaynes43/dev-env/issues/1137)) ([e28fbd8](https://github.com/thaynes43/dev-env/commit/e28fbd8ccc3251b86431e58909224407e9d8cc6b))
* **usagecollector:** an interrupted poll no longer ends a live Cursor collection (OP867) ([#1169](https://github.com/thaynes43/dev-env/issues/1169)) ([e8f8184](https://github.com/thaynes43/dev-env/commit/e8f818469cfb4aa5506db6027302d79439d669da))

## [2.109.0](https://github.com/thaynes43/dev-env/compare/v2.108.0...v2.109.0) (2026-11-13)


### Features

* **agentd:** an agent renames a running session by a guarded typed rename, off by default (DESIGN-065 slice 3, OP787) ([#1127](https://github.com/thaynes43/dev-env/issues/1127)) ([96d4fcd](https://github.com/thaynes43/dev-env/commit/96d4fcd77de437c6a8d5b1aaed97a7dd2efe90f8))
* **keeper:** page Tom once per failed, lost or escalated summoned session, off by default (DESIGN-064 6.8, OP782) ([#1102](https://github.com/thaynes43/dev-env/issues/1102)) ([331ff7b](https://github.com/thaynes43/dev-env/commit/331ff7b3e896396c74bfc888def8a78c0446911a))
* **operator:** a quota-held curation run closes quota-hold-expired, and its hold names the numbers (DESIGN-064 6.9, OP790) ([#1119](https://github.com/thaynes43/dev-env/issues/1119)) ([42552fa](https://github.com/thaynes43/dev-env/commit/42552fa343ac24a62db1072313f44823da561f73))

## [2.108.0](https://github.com/thaynes43/dev-env/compare/v2.107.0...v2.108.0) (2026-11-13)


### Features

* **agentd:** no summoned session starts a provider twice or past its start deadline (DESIGN-064 5.9, OP780) ([#1100](https://github.com/thaynes43/dev-env/issues/1100)) ([ff0c9e8](https://github.com/thaynes43/dev-env/commit/ff0c9e8e74da14ef5ed901b89da1caff6ca65a06))

## [2.107.0](https://github.com/thaynes43/dev-env/compare/v2.106.0...v2.107.0) (2026-11-13)


### Features

* **api:** an optional session title set at create and passed to Remote Control (DESIGN-065 slice 1, OP785) ([#1104](https://github.com/thaynes43/dev-env/issues/1104)) ([e6f36eb](https://github.com/thaynes43/dev-env/commit/e6f36eb8792defa56e75f678ddbdf6e501831705))
* **apiserver:** a create past its pool is Queued and the queues hold across both API replicas (DESIGN-064 5.9, OP778) ([#1094](https://github.com/thaynes43/dev-env/issues/1094)) ([0977582](https://github.com/thaynes43/dev-env/commit/09775825dbabd2e6f25c4d641763f4c256b69daf))
* **controller:** a hung, held, lost or stopped summoned session is closed once and frees its lane (DESIGN-064 6.6 and 6.7, OP779) ([#1095](https://github.com/thaynes43/dev-env/issues/1095)) ([59169f1](https://github.com/thaynes43/dev-env/commit/59169f1ff9685a73945df985b372abe304659188))
* **controller:** a summoned session gets a pod only after the leader admits it (DESIGN-064 5.9, OP777) ([#1091](https://github.com/thaynes43/dev-env/issues/1091)) ([c4bc870](https://github.com/thaynes43/dev-env/commit/c4bc870d914e48d2ac446e29ba39b6ba58c7d34a))
* **operator:** summoned upgrades and curation wait while the plan's usage window is past a line set by flag (DESIGN-064 6.9, OP783) ([#1101](https://github.com/thaynes43/dev-env/issues/1101)) ([14f42c9](https://github.com/thaynes43/dev-env/commit/14f42c986c244c339d54329213eee39ea65d27d0))

## [2.106.0](https://github.com/thaynes43/dev-env/compare/v2.105.0...v2.106.0) (2026-11-12)


### Features

* **apiserver:** a summoned session reports its outcome and an unreported one is closed (DESIGN-064 6.6, OP740) ([#1088](https://github.com/thaynes43/dev-env/issues/1088)) ([db8f0a3](https://github.com/thaynes43/dev-env/commit/db8f0a3f497ace8505b1f50d42da70002fcf9158))
* **apiserver:** a summoning create is charged in the create ledger before its session, repeats safely and stops at its hour and pool (DESIGN-064 5.9, OP758) ([#1085](https://github.com/thaynes43/dev-env/issues/1085)) ([ac1bbb5](https://github.com/thaynes43/dev-env/commit/ac1bbb580e3f27e1dae2794a8b5f945e2693804c))
* **apiserver:** summoning callers are admitted under their policy and the platform writes the brief (DESIGN-064 6.4 and 5.6, OP757) ([#1081](https://github.com/thaynes43/dev-env/issues/1081)) ([4534516](https://github.com/thaynes43/dev-env/commit/4534516d5034bea2a497923e5b74d627d2b5432a))
* **apiserver:** summoning creates are off until --summon-create-kinds names their kind (DESIGN-064 5.9, OP770) ([#1090](https://github.com/thaynes43/dev-env/issues/1090)) ([0727ede](https://github.com/thaynes43/dev-env/commit/0727ede06360546d574ca0dbb849d0cfe84099a9))
* **keeper:** a second App token loop for the ops bot, off by default (DESIGN-064 6.2, OP736) ([#1078](https://github.com/thaynes43/dev-env/issues/1078)) ([1ae9c7c](https://github.com/thaynes43/dev-env/commit/1ae9c7ca2c0595157ab93bab74ff8640b3896ad7))
* **templates:** a profile's remote-only env and mounts (DESIGN-064 6.3, OP765) ([#1083](https://github.com/thaynes43/dev-env/issues/1083)) ([4710923](https://github.com/thaynes43/dev-env/commit/4710923d3c5c8322b8205b32f4978d5cde2999b9))


### Bug Fixes

* **deps:** update module github.com/jackc/pgx/v5 to v5.13.0 ([#1086](https://github.com/thaynes43/dev-env/issues/1086)) ([3a7213f](https://github.com/thaynes43/dev-env/commit/3a7213f4e591b22bef2d55d891d00bb8dd24625c))
* **deps:** update module golang.org/x/crypto to v0.59.0 ([#1087](https://github.com/thaynes43/dev-env/issues/1087)) ([d8825fe](https://github.com/thaynes43/dev-env/commit/d8825fec0d383ca82bd3433d3eb3898f074f7bf6))

## [2.105.0](https://github.com/thaynes43/dev-env/compare/v2.104.0...v2.105.0) (2026-11-11)


### Features

* **api:** CallerPolicy summon schema and the AgentSession summon fields (DESIGN-064 6.4, OP756) ([#1079](https://github.com/thaynes43/dev-env/issues/1079)) ([6620120](https://github.com/thaynes43/dev-env/commit/66201204c557bb6cb6f399a43bf9c20e305b3ab3))


### Bug Fixes

* **codexhost:** a host one release behind stays usable; a thread start that starts nothing says so (OP709) ([#1077](https://github.com/thaynes43/dev-env/issues/1077)) ([83a125e](https://github.com/thaynes43/dev-env/commit/83a125e6eb1129181048d79ed11e371c9c98f8cc))

## [2.104.0](https://github.com/thaynes43/dev-env/compare/v2.103.0...v2.104.0) (2026-11-11)


### Features

* **parent:** a parent's own held wait for new notes, agent-run parent wait-any (DESIGN-062 slice 6b, OP708) ([#1074](https://github.com/thaynes43/dev-env/issues/1074)) ([b65a41c](https://github.com/thaynes43/dev-env/commit/b65a41c98281c15f9cefd5db285482a6128c777a))

## [2.103.0](https://github.com/thaynes43/dev-env/compare/v2.102.0...v2.103.0) (2026-11-11)


### Features

* **codexhost:** choose and lease a paired Codex host, routes off by default (DESIGN-063 slice 2, OP699) ([#1070](https://github.com/thaynes43/dev-env/issues/1070)) ([5ffdada](https://github.com/thaynes43/dev-env/commit/5ffdada50d346e9fc4e55388d692708b3e3e7ef8))
* **retention:** release parent notes once their child session is gone (DESIGN-062 slice 5, OP688) ([#1060](https://github.com/thaynes43/dev-env/issues/1060)) ([a5e8032](https://github.com/thaynes43/dev-env/commit/a5e803280c9bf3581689f7f0eb648974c709ea33))


### Bug Fixes

* **coordinator:** the brief lets a coordinator ask its parent through parent notes (OP706) ([#1071](https://github.com/thaynes43/dev-env/issues/1071)) ([6bc602c](https://github.com/thaynes43/dev-env/commit/6bc602c55b01de247958dfebb9ab8876aa0125f7))

## [2.102.0](https://github.com/thaynes43/dev-env/compare/v2.101.1...v2.102.0) (2026-11-11)


### Features

* **parent:** let a Meatball caller read and answer its sessions (OP687) ([#1061](https://github.com/thaynes43/dev-env/issues/1061)) ([7cc86a8](https://github.com/thaynes43/dev-env/commit/7cc86a80fbc6e9c500b9657c4c6d62e49770947d))

## [2.101.1](https://github.com/thaynes43/dev-env/compare/v2.101.0...v2.101.1) (2026-11-11)


### Bug Fixes

* **thread:** read Codex agent messages under ThreadItemEntry (OP694) ([#1063](https://github.com/thaynes43/dev-env/issues/1063)) ([1f2ea7b](https://github.com/thaynes43/dev-env/commit/1f2ea7b1c4f44f2e156753aa9a742c5ce3f4971c))

## [2.101.0](https://github.com/thaynes43/dev-env/compare/v2.100.0...v2.101.0) (2026-11-10)


### Features

* **agent-run:** thread status, an observe-only recheck of a Codex thread's first response (OP492) ([#1052](https://github.com/thaynes43/dev-env/issues/1052)) ([9204125](https://github.com/thaynes43/dev-env/commit/92041252ac5bc285fa0f112989410806f2b0d5fc))
* **broker:** open a grant Ask and apply one answer (ADR-021) (OP525) ([#1041](https://github.com/thaynes43/dev-env/issues/1041)) ([7980695](https://github.com/thaynes43/dev-env/commit/7980695c3605b876f249837ce5b97c891b9fa4ed))
* **coordination:** store a parent note without refusing today's inbox (OP684) ([#1055](https://github.com/thaynes43/dev-env/issues/1055)) ([8b5419e](https://github.com/thaynes43/dev-env/commit/8b5419e967156ef9f53e6e60d02b12df313ab3ec))
* **frontdoor:** annotate tools and serve standing authority (OP546) ([#1051](https://github.com/thaynes43/dev-env/issues/1051)) ([362ad2d](https://github.com/thaynes43/dev-env/commit/362ad2d2225bda56b520bd3ad80310d877f6ed34))
* **parent:** let a child reach its session parent (OP685) ([#1057](https://github.com/thaynes43/dev-env/issues/1057)) ([4a2266c](https://github.com/thaynes43/dev-env/commit/4a2266c88fd100bb4b9974f4bfa9efd466112213))


### Bug Fixes

* **agent-run:** return at once when a Claude agent is login-required (OP539) ([#1047](https://github.com/thaynes43/dev-env/issues/1047)) ([d644086](https://github.com/thaynes43/dev-env/commit/d6440863a87fabb13475b49fc642cd34d92157d6))
* **cleanup:** keep a task clean-up refusal out of DevEnvRescueFailed (OP544) ([#1049](https://github.com/thaynes43/dev-env/issues/1049)) ([4118ac8](https://github.com/thaynes43/dev-env/commit/4118ac83598049852fbd5650a4d66873c7047680))
* **frontdoor:** close work left by the caller’s finished coordinator ([#1054](https://github.com/thaynes43/dev-env/issues/1054)) ([50d13f0](https://github.com/thaynes43/dev-env/commit/50d13f059206e3a8bf69a4b2313e5e334dd6adf8))

## [2.100.0](https://github.com/thaynes43/dev-env/compare/v2.99.0...v2.100.0) (2026-11-10)


### Features

* **frontdoor:** Meatball backlog tools and coordinator door ([#1038](https://github.com/thaynes43/dev-env/issues/1038)) ([8b23ee1](https://github.com/thaynes43/dev-env/commit/8b23ee1ec7b58058ad7d5a18c7925720533d370a))
* keep task usage totals after a Session is cleaned up (OP524) ([#1040](https://github.com/thaynes43/dev-env/issues/1040)) ([55a7aaa](https://github.com/thaynes43/dev-env/commit/55a7aaa94a386a9e2c3546630fa0a681e8b0b544))


### Bug Fixes

* **agent-run:** a started agent reports busy, idle or waiting, never "running" (OP531) ([#1045](https://github.com/thaynes43/dev-env/issues/1045)) ([fc58b5c](https://github.com/thaynes43/dev-env/commit/fc58b5ce0a393b4c8934807a9048389c83a25918))
* **cleanup:** wait for the node to drop the HOME volume before the delete refuses (OP535) ([#1046](https://github.com/thaynes43/dev-env/issues/1046)) ([6a8541b](https://github.com/thaynes43/dev-env/commit/6a8541b25487d2223ddd69905bb6ebf7a0d2c873))

## [2.99.0](https://github.com/thaynes43/dev-env/compare/v2.98.0...v2.99.0) (2026-11-10)


### Features

* **agent-run:** start a bounded coordinator with one command (DESIGN-060 7.2) (OP527) ([#1033](https://github.com/thaynes43/dev-env/issues/1033)) ([a2c72b3](https://github.com/thaynes43/dev-env/commit/a2c72b3acb779fcea49c5879965e003b14ecf229))
* **api:** Meatball's own caller identity, the first CallerPolicy (DESIGN-060 7.1) (OP526) ([#1027](https://github.com/thaynes43/dev-env/issues/1027)) ([2958e1a](https://github.com/thaynes43/dev-env/commit/2958e1a0638434d8eaf0c93e6930796ef1312765))
* **asks:** the grant Ask kind, its typed scope and limits; sessions cannot create one (ADR-021 build steps 1 and 2) (OP525) ([#1037](https://github.com/thaynes43/dev-env/issues/1037)) ([d0927fc](https://github.com/thaynes43/dev-env/commit/d0927fc2353a66c726cd419d0c606141652c5deb))
* **cleanup:** the expiry record's bundle field and agentd's strict rescue, rescue-verify and drop-log (DESIGN-061 part 1) (OP519) ([#1022](https://github.com/thaynes43/dev-env/issues/1022)) ([376cd9b](https://github.com/thaynes43/dev-env/commit/376cd9bd21e89ab4bbbf101b888d1bbb193f5d1c))
* **cleanup:** the operator's task-session clean-up path, default off (DESIGN-061 part 2) (OP520) ([#1036](https://github.com/thaynes43/dev-env/issues/1036)) ([8342820](https://github.com/thaynes43/dev-env/commit/83428207d7662a079ddcdcfe3a3484442040d115))
* **portal:** a session usage reading leads with the week's percent, its reset and its age; plain Cursor tile (OP534, OP532) ([#1039](https://github.com/thaynes43/dev-env/issues/1039)) ([413c01c](https://github.com/thaynes43/dev-env/commit/413c01c6284196fe67347331b8527fe2aff452dc))
* **portal:** age a last-reported usage percent, and drop it after its reset (DESIGN-059 section 8) (OP523) ([#1034](https://github.com/thaynes43/dev-env/issues/1034)) ([257061d](https://github.com/thaynes43/dev-env/commit/257061ddff7d9df6701ef58cbd98824e7c17b0a9))


### Bug Fixes

* **agent-run:** agent start follows --wait when starting a remote Claude session (OP531) ([#1028](https://github.com/thaynes43/dev-env/issues/1028)) ([20ceb2b](https://github.com/thaynes43/dev-env/commit/20ceb2b9b0399f7a1a2765cc624947d33bc08c37))
* **apiserver:** make TestEnvtestOwnedAuthorityLatencyComposition deterministic (OP533) ([#1035](https://github.com/thaynes43/dev-env/issues/1035)) ([1c5f191](https://github.com/thaynes43/dev-env/commit/1c5f191c74cb48267ef86a99368ebe016376ab00))
* **deps:** update module golang.org/x/oauth2 to v0.38.0 ([#1024](https://github.com/thaynes43/dev-env/issues/1024)) ([028776f](https://github.com/thaynes43/dev-env/commit/028776f50d2bcf2ba33155ebb9386ccbf52d0ce9))
* **deps:** update module golang.org/x/sys to v0.50.0 ([#1025](https://github.com/thaynes43/dev-env/issues/1025)) ([33cc8ff](https://github.com/thaynes43/dev-env/commit/33cc8ff414f302957bc1044af424ffa5254d6cdc))

## [2.98.0](https://github.com/thaynes43/dev-env/compare/v2.97.0...v2.98.0) (2026-11-10)


### Features

* **usage:** passive allowance readings from running sessions (DESIGN-059 slice 1) (OP509) ([#1018](https://github.com/thaynes43/dev-env/issues/1018)) ([25b7724](https://github.com/thaynes43/dev-env/commit/25b77247cdacb77a631d701b8bfab3364eea9355))


### Bug Fixes

* **operator:** take a kubelet-reported ContainerStatusUnknown as a stopped executor (OP515) ([#1019](https://github.com/thaynes43/dev-env/issues/1019)) ([b179e35](https://github.com/thaynes43/dev-env/commit/b179e354bcfa3ec688e30097fda18bc283d37c15))

## [2.97.0](https://github.com/thaynes43/dev-env/compare/v2.96.0...v2.97.0) (2026-11-09)


### Features

* **agent:** carry the Go toolchain in the agent image (OP504) ([#1013](https://github.com/thaynes43/dev-env/issues/1013)) ([69662d4](https://github.com/thaynes43/dev-env/commit/69662d4ffae333abd0019cf60d9b6008aaceb24c))
* **agentd:** Cursor as a v2 task provider (OP500) ([#1009](https://github.com/thaynes43/dev-env/issues/1009)) ([2b2ec45](https://github.com/thaynes43/dev-env/commit/2b2ec45539b9103d8d8871661b5f24406927acfb))
* **apiserver:** run a workbench session's workers on the default profile unless it names one (OP502) ([#1014](https://github.com/thaynes43/dev-env/issues/1014)) ([f002f49](https://github.com/thaynes43/dev-env/commit/f002f49512682f291d5eb7e0a89421988780355c))


### Bug Fixes

* **operator:** say what is true of a reaped private session (OP490) ([#1011](https://github.com/thaynes43/dev-env/issues/1011)) ([37b8de7](https://github.com/thaynes43/dev-env/commit/37b8de75863b2d599f269fedf5a0039d17276530))

## [2.96.0](https://github.com/thaynes43/dev-env/compare/v2.95.0...v2.96.0) (2026-11-09)


### Features

* **apiserver:** start a Codex thread for a session caller through the API (OP495) ([#1007](https://github.com/thaynes43/dev-env/issues/1007)) ([0864805](https://github.com/thaynes43/dev-env/commit/0864805ce809a7ecac55acf515929c9860cf22f4))

## [2.95.0](https://github.com/thaynes43/dev-env/compare/v2.94.0...v2.95.0) (2026-11-09)


### Features

* **agent-run:** generic phone-visible thread launch, always-allow by contract (OP489) ([#1005](https://github.com/thaynes43/dev-env/issues/1005)) ([6acc6ca](https://github.com/thaynes43/dev-env/commit/6acc6ca9a7ef83f37bafa0210458411fac9bcef4))
* **operator:** wire --enable-scheduled-work-api, default off (DESIGN-054 S5b) ([#1004](https://github.com/thaynes43/dev-env/issues/1004)) ([43bccbd](https://github.com/thaynes43/dev-env/commit/43bccbd9c206c62ac43d75a264931ee7db893826))
* **reminders:** projection Reminder for scheduled-work calendar sync (DESIGN-054 S4) ([#917](https://github.com/thaynes43/dev-env/issues/917)) ([57073d7](https://github.com/thaynes43/dev-env/commit/57073d74ab57ec640d038ca8c1fe3fc37ca4cf17))


### Bug Fixes

* **agent-run:** show Remote Control state and correct the remote login hints ([#1002](https://github.com/thaynes43/dev-env/issues/1002)) ([276cba2](https://github.com/thaynes43/dev-env/commit/276cba20370eb38078254c46d849e1a0be9243d4))
* **agent:** pin Claude Code 2.1.321 for Fable 5.2 ([#1006](https://github.com/thaynes43/dev-env/issues/1006)) ([57fb138](https://github.com/thaynes43/dev-env/commit/57fb138d104e2f9eb6da47ae989e9e2e0bcfedcd))

## [2.94.0](https://github.com/thaynes43/dev-env/compare/v2.93.0...v2.94.0) (2026-11-09)


### Features

* **agent:** add opwork-mcp, an OpenProject MCP server ([#485](https://github.com/thaynes43/dev-env/issues/485)) ([#998](https://github.com/thaynes43/dev-env/issues/998)) ([0fa6c6b](https://github.com/thaynes43/dev-env/commit/0fa6c6be3e643adf9b112ed70ee41e116e1b0d35))
* **controller:** retry a rescue that failed for a transient reason only, with backoff ([#486](https://github.com/thaynes43/dev-env/issues/486)) ([#1000](https://github.com/thaynes43/dev-env/issues/1000)) ([b130880](https://github.com/thaynes43/dev-env/commit/b130880186c0a1d6af9c60d4cd80e0f96a74fd72))

## [2.93.0](https://github.com/thaynes43/dev-env/compare/v2.92.1...v2.93.0) (2026-11-09)


### Features

* **agentd:** disabled local Cursor answer task integration (frozen Studio packet) ([#993](https://github.com/thaynes43/dev-env/issues/993)) ([b880397](https://github.com/thaynes43/dev-env/commit/b88039709489af8735b65388c53cb84b3e20a922))
* **delegatedresult:** pure delegated-result codec (frozen Studio slice) ([#995](https://github.com/thaynes43/dev-env/issues/995)) ([1f6c01a](https://github.com/thaynes43/dev-env/commit/1f6c01aae636f3953895ed820b1e8b6e4b43f633))
* **release:** ship agent-run binaries with each release; hint --project for Codex tasks ([#994](https://github.com/thaynes43/dev-env/issues/994)) ([9b285cc](https://github.com/thaynes43/dev-env/commit/9b285cc773ad8372889625a5f0b9c7e5d6eed9db))


### Bug Fixes

* **operator:** bound Event notes to the API limit ([#991](https://github.com/thaynes43/dev-env/issues/991)) ([9a37227](https://github.com/thaynes43/dev-env/commit/9a37227f042afe32f0a35ff34fb8e84458b9f8ca))

## [2.92.1](https://github.com/thaynes43/dev-env/compare/v2.92.0...v2.92.1) (2026-11-08)


### Bug Fixes

* **agentd:** preserve bounded Codex command outcomes ([#987](https://github.com/thaynes43/dev-env/issues/987)) ([6b3d765](https://github.com/thaynes43/dev-env/commit/6b3d7651c90b9a1e79dc305a9ac16896efe24aaa))

## [2.92.0](https://github.com/thaynes43/dev-env/compare/v2.91.3...v2.92.0) (2026-11-08)


### Features

* **agent:** package ACP helpers with offline smoke coverage ([#985](https://github.com/thaynes43/dev-env/issues/985)) ([1c12518](https://github.com/thaynes43/dev-env/commit/1c12518bbf5b7f84803e1b4a432575ca50fa4e4c))

## [2.91.3](https://github.com/thaynes43/dev-env/compare/v2.91.2...v2.91.3) (2026-11-07)


### Bug Fixes

* **openproject:** sync original failure diagnostics ([#982](https://github.com/thaynes43/dev-env/issues/982)) ([bc00617](https://github.com/thaynes43/dev-env/commit/bc006170e7d6ab002f0703dca60dedf8c8a1adcd))

## [2.91.2](https://github.com/thaynes43/dev-env/compare/v2.91.1...v2.91.2) (2026-11-07)


### Bug Fixes

* **openproject:** sync truthful flush exit handling ([#980](https://github.com/thaynes43/dev-env/issues/980)) ([f93413b](https://github.com/thaynes43/dev-env/commit/f93413b079ef25d5fcc6f561ea82608b1f0c03a0))

## [2.91.1](https://github.com/thaynes43/dev-env/compare/v2.91.0...v2.91.1) (2026-11-07)


### Bug Fixes

* **openproject:** sync missing and permission-denied helper launch handling ([#978](https://github.com/thaynes43/dev-env/issues/978)) ([072807b](https://github.com/thaynes43/dev-env/commit/072807b0d346d10fd49470b53b73ad8d5d06d4d5))

## [2.91.0](https://github.com/thaynes43/dev-env/compare/v2.90.0...v2.91.0) (2026-11-07)


### Features

* **agentd:** skip the automatic Claude continue when the projected account changes ([#918](https://github.com/thaynes43/dev-env/issues/918)) ([cdafa51](https://github.com/thaynes43/dev-env/commit/cdafa51b09fd9bc45239a6e6e3fce1bad9d8bc9c))
* **apiserver:** serve the scheduled-work routes (DESIGN-054 S5b) ([#916](https://github.com/thaynes43/dev-env/issues/916)) ([14160aa](https://github.com/thaynes43/dev-env/commit/14160aad760b262fc6e5cc20d69f9908cb4c4569))
* **cursor:** menu-key opens /usage and closes it with one checked Escape ([#960](https://github.com/thaynes43/dev-env/issues/960)) ([e753cb7](https://github.com/thaynes43/dev-env/commit/e753cb7166953d47f95b0e3a548314a121b2c7f6))
* **portal:** dev-env-portal db-check, a read-only database probe (OP477) ([#950](https://github.com/thaynes43/dev-env/issues/950)) ([8daf137](https://github.com/thaynes43/dev-env/commit/8daf137a44b07df93a9889b74914192d2435e87e))
* **portal:** local test instance drives send, launch, history and Asks answers (OP479) ([#946](https://github.com/thaynes43/dev-env/issues/946)) ([92845ab](https://github.com/thaynes43/dev-env/commit/92845ab55fa1e7f3e79f4c4c8d8b0c3b430ba364))
* **portal:** local test instance on loopback with fixture data (DESIGN-055) ([#944](https://github.com/thaynes43/dev-env/issues/944)) ([db04029](https://github.com/thaynes43/dev-env/commit/db04029e59d1bec08beb2f97e8a1f63be6327714))
* **recovery:** add partial source checkpoint handoff foundation ([#976](https://github.com/thaynes43/dev-env/issues/976)) ([5036426](https://github.com/thaynes43/dev-env/commit/50364263c5d1eb7564876d037b06acfb4dc60c38))
* **scheduledwork:** emit pages from the executor and releaser (DESIGN-054 S4b) ([#914](https://github.com/thaynes43/dev-env/issues/914)) ([790191b](https://github.com/thaynes43/dev-env/commit/790191bce00cb6a4e7596c65014e65742bbc5705))
* **scripts:** cursor-interactive-session answer, one approved prompt choice under the helper lock (OP399 SK3) ([#924](https://github.com/thaynes43/dev-env/issues/924)) ([ece3e83](https://github.com/thaynes43/dev-env/commit/ece3e83d3cca7f5eab02398a6eae2b4a44ae01e2))
* **scripts:** menu-key sends one guarded Enter to the live /run-everything row (OP192) ([#959](https://github.com/thaynes43/dev-env/issues/959)) ([209411d](https://github.com/thaynes43/dev-env/commit/209411d1c32b063f329107d91d5c5fe30a562f9c))
* **templates:** a rollout can hold automatic drain for one image (OP385 DR1) ([#925](https://github.com/thaynes43/dev-env/issues/925)) ([186d657](https://github.com/thaynes43/dev-env/commit/186d657722f64064883936789ba6028c75830b92))
* **usage:** add exact supplemental native reader binding ([#973](https://github.com/thaynes43/dev-env/issues/973)) ([a05002d](https://github.com/thaynes43/dev-env/commit/a05002d86991abc9767854f98ee73c0c1cd43339))
* **usage:** OP192 S1 shows a Not connected Grok row; store accepts it (R1, no producer change) ([#940](https://github.com/thaynes43/dev-env/issues/940)) ([a33a927](https://github.com/thaynes43/dev-env/commit/a33a9274af23d1216aff85a9e6a39c2964a1a5fc))
* **usage:** preserve Codex ordinary usage diagnostic ([#975](https://github.com/thaynes43/dev-env/issues/975)) ([1db8599](https://github.com/thaynes43/dev-env/commit/1db859949f758ed0952dc36ba04a647ccef5ecd3))


### Bug Fixes

* **agent:** sync opwork Formattable update fix from haynes-ops (Studio [#423](https://github.com/thaynes43/dev-env/issues/423)) ([#933](https://github.com/thaynes43/dev-env/issues/933)) ([a41fb67](https://github.com/thaynes43/dev-env/commit/a41fb675bada7858dc1cdf1b7d9cff3e6d7a3b00))
* **allowance:** label exhausted windows individually ([#965](https://github.com/thaynes43/dev-env/issues/965)) ([c272a83](https://github.com/thaynes43/dev-env/commit/c272a83f2f313b841a8370b20dcce0892b36e2d1))
* **apiserver:** send the task budget stall field only to clients that ask (OP385 C3) ([#922](https://github.com/thaynes43/dev-env/issues/922)) ([2289205](https://github.com/thaynes43/dev-env/commit/2289205f1cd2363d4744bb3236007c20c4720030))
* **controller:** keep RemovalBlocked's transition time so an unchanged session writes no status (haynes-ops[#4663](https://github.com/thaynes43/dev-env/issues/4663)) ([#934](https://github.com/thaynes43/dev-env/issues/934)) ([ce38fd8](https://github.com/thaynes43/dev-env/commit/ce38fd83536fcc11350f47cf271c39558caed9d8))
* **controller:** never auto-drain a waiting session on a revision change (OP385) ([#923](https://github.com/thaynes43/dev-env/issues/923)) ([3aecbaf](https://github.com/thaynes43/dev-env/commit/3aecbaf7175a56ffd4c3edd881f4426eebe6b0a1))
* **cursor:** bind exact changed-files footer in command decisions ([#962](https://github.com/thaynes43/dev-env/issues/962)) ([2218d66](https://github.com/thaynes43/dev-env/commit/2218d6657f1c4b4efc9d7b74a693db91a845ad8c))
* **cursor:** bind longer command prompts for rejection only ([#963](https://github.com/thaynes43/dev-env/issues/963)) ([985750a](https://github.com/thaynes43/dev-env/commit/985750ad04720cee452c7cef30e417bdb779a473))
* **cursor:** deliver bound Skip feedback without a new turn ([#964](https://github.com/thaynes43/dev-env/issues/964)) ([bf3f249](https://github.com/thaynes43/dev-env/commit/bf3f2493600c680959bfd60d90a81768d28e9674))
* **cursor:** qualify one native file-write approval ([#968](https://github.com/thaynes43/dev-env/issues/968)) ([ede2435](https://github.com/thaynes43/dev-env/commit/ede243549d7c7095a4e390ff9266da50203407df))
* **cursor:** refuse drafts that would hide the viewport ([#971](https://github.com/thaynes43/dev-env/issues/971)) ([044d4df](https://github.com/thaynes43/dev-env/commit/044d4df9c8969cb8e21761f48ee62edb8e9190c2))
* **cursor:** usage-menu binds the live layout (draft first, inline menu below) ([#961](https://github.com/thaynes43/dev-env/issues/961)) ([f947e3b](https://github.com/thaynes43/dev-env/commit/f947e3b30c97576a5045a46427763b59a4a2306d))
* **deps:** update module github.com/go-jose/go-jose/v4 to v4.1.9 ([#954](https://github.com/thaynes43/dev-env/issues/954)) ([8813f9a](https://github.com/thaynes43/dev-env/commit/8813f9ab8edae48bf0277602000b1cdc85099c4e))
* **portal:** send the session pages' Referrer-Policy as same-origin (OP480) ([#948](https://github.com/thaynes43/dev-env/issues/948)) ([1a705e7](https://github.com/thaynes43/dev-env/commit/1a705e7a7938f6e9b84884039062768c3a2adf49))
* **scripts:** cursor-interactive-session answer binds one paired box and refuses nested boxes (OP399 SK3) ([#932](https://github.com/thaynes43/dev-env/issues/932)) ([8326e2d](https://github.com/thaynes43/dev-env/commit/8326e2d27d3dc88ca544458c8f414156ddfb36fd))
* **scripts:** cursor-interactive-session answer binds the exact prompt and one trust path (OP399 SK3) ([#926](https://github.com/thaynes43/dev-env/issues/926)) ([7a521bc](https://github.com/thaynes43/dev-env/commit/7a521bcbf41dea2336e38da8ffd342aee51612dc))
* **scripts:** cursor-interactive-session answers Cursor's command-approval prompt with Run once only (OP399 SK3) ([#942](https://github.com/thaynes43/dev-env/issues/942)) ([77f51c1](https://github.com/thaynes43/dev-env/commit/77f51c15b46cfe5610a23b46d1e1c11974334729))
* **scripts:** cursor-interactive-session binds Cursor's queued command approvals (OP399 SK3) ([#943](https://github.com/thaynes43/dev-env/issues/943)) ([7e2fe46](https://github.com/thaynes43/dev-env/commit/7e2fe46827144210f5d7bcf8b6146b069bf71e07))
* **scripts:** cursor-interactive-session classifies prompts on the visible screen only (OP399 SK3) ([#936](https://github.com/thaynes43/dev-env/issues/936)) ([5bf24fe](https://github.com/thaynes43/dev-env/commit/5bf24fec3fc534f1c9901b5f8d14baa2fd1d2fde))
* **scripts:** cursor-interactive-session reads an answered trust box across history (OP399 SK3) ([#939](https://github.com/thaynes43/dev-env/issues/939)) ([832963e](https://github.com/thaynes43/dev-env/commit/832963e74b76f88b77a1d41be4a62f909f98153d))
* **scripts:** cursor-interactive-session recognizes the trust box it already answered (OP399 SK3) ([#937](https://github.com/thaynes43/dev-env/issues/937)) ([6775ec2](https://github.com/thaynes43/dev-env/commit/6775ec2341390637baa5166c4ed05070089cbe24))
* **scripts:** cursor-interactive-session rejects the shown Cursor command with one ctrl-c (OP399 SK3) ([#945](https://github.com/thaynes43/dev-env/issues/945)) ([96aff8c](https://github.com/thaynes43/dev-env/commit/96aff8cad2a24e80fdf49bc03e1f5bb591d22c19))
* **scripts:** cursor-interactive-session reply waits for the text to show before Enter (OP399 SK3) ([#947](https://github.com/thaynes43/dev-env/issues/947)) ([52e0f93](https://github.com/thaynes43/dev-env/commit/52e0f93e0333bb6f07160d6c8285f092741f1da4))
* **usage:** distinguish failed attempts in cached status ([#974](https://github.com/thaynes43/dev-env/issues/974)) ([0094431](https://github.com/thaynes43/dev-env/commit/0094431cf4076bf7a77ed646c56a37a117ea8bc2))

## [2.90.0](https://github.com/thaynes43/dev-env/compare/v2.89.1...v2.90.0) (2026-11-04)


### Features

* **agent-run:** scheduled-work wire types and agent-run schedule (DESIGN-054 S5a) ([#906](https://github.com/thaynes43/dev-env/issues/906)) ([f50afa6](https://github.com/thaynes43/dev-env/commit/f50afa693072e6ce6adc24e859af86a959385b5c))
* **agentd:** refuse a scheduled session's late first launch (DESIGN-054 S3c) ([#900](https://github.com/thaynes43/dev-env/issues/900)) ([fcef77c](https://github.com/thaynes43/dev-env/commit/fcef77cda637c74ae4b6f70e5d605e0bb1e3420a))
* **agentd:** report bounded HOME bytes and inodes headroom (reporting only) ([#894](https://github.com/thaynes43/dev-env/issues/894)) ([df065ff](https://github.com/thaynes43/dev-env/commit/df065ff4952205872d76a84bf13ba97926de3f4a))
* **api:** ScheduledWork CRD types and shared schedule (DESIGN-054 S2) ([#898](https://github.com/thaynes43/dev-env/issues/898)) ([ef2802b](https://github.com/thaynes43/dev-env/commit/ef2802b88b52ae0f3c08ce4389c257fc0b27ae13))
* **auth:** show a provider-rejected Claude login before its local expiry ([#896](https://github.com/thaynes43/dev-env/issues/896)) ([a6d0c9f](https://github.com/thaynes43/dev-env/commit/a6d0c9fd71b2e5460620d3da0f70cdb9a6b23890))
* **controller:** scheduled-work session-end rule and releaser (DESIGN-054 S3a) ([#901](https://github.com/thaynes43/dev-env/issues/901)) ([e0d5f2d](https://github.com/thaynes43/dev-env/commit/e0d5f2dab674bd368ab1c34fa27b78eab077a728))
* **operator:** scheduled-work executor core, default off (DESIGN-054 S3b1) ([#903](https://github.com/thaynes43/dev-env/issues/903)) ([dfc2ca8](https://github.com/thaynes43/dev-env/commit/dfc2ca8bea44b45ca61aeb6d137f821ad8f62c7f))
* **scheduledwork:** authority and template decisions, pure package (DESIGN-054 S3b2 phase 1) ([#904](https://github.com/thaynes43/dev-env/issues/904)) ([150f8ff](https://github.com/thaynes43/dev-env/commit/150f8fff2424c23949f7ee3da50340c53dbf5cb4))
* **scheduledwork:** page Reminders package (DESIGN-054 S4a) ([#907](https://github.com/thaynes43/dev-env/issues/907)) ([ae20567](https://github.com/thaynes43/dev-env/commit/ae205672d5ba635cd4d231b2938ebf833b2323f5))
* **scheduledwork:** wire the real authority and template sources (DESIGN-054 S3b2 phase 2) ([#905](https://github.com/thaynes43/dev-env/issues/905)) ([cfbe0db](https://github.com/thaynes43/dev-env/commit/cfbe0db6d5f0a97a2fb3db24c3eb3937dd289645))
* **taskbudget:** the 60-minute stall is a signal, not a stop (decision 94, OP400) ([#909](https://github.com/thaynes43/dev-env/issues/909)) ([384d6e8](https://github.com/thaynes43/dev-env/commit/384d6e8a86e592055711e3ef13aa4e155ff4e579))
* **usage:** accept a retained eviction observation as the old-Pod witness ([#888](https://github.com/thaynes43/dev-env/issues/888)) ([2d42e72](https://github.com/thaynes43/dev-env/commit/2d42e7211c88b1aac97451b10fb288c95830471b))
* **usage:** classify refused Cursor terminal characters by Unicode class ([#889](https://github.com/thaynes43/dev-env/issues/889)) ([84fa61c](https://github.com/thaynes43/dev-env/commit/84fa61c36a6a75f04aa32e601174978103f27023))
* **usage:** narrow the Cursor pictograph refusal class ([#893](https://github.com/thaynes43/dev-env/issues/893)) ([1365b60](https://github.com/thaynes43/dev-env/commit/1365b60ad18ae3d85688ae807da99dfc6074ff36))
* **usage:** operator-native allowance handoff with in-slot backup ([#887](https://github.com/thaynes43/dev-env/issues/887)) ([821c69a](https://github.com/thaynes43/dev-env/commit/821c69af6438a84e78194485fb4d6def6da02853))
* **usage:** qualify Claude Code 2.1.312 for the zero-turn usage read ([#890](https://github.com/thaynes43/dev-env/issues/890)) ([6fd5ce1](https://github.com/thaynes43/dev-env/commit/6fd5ce1fb4c0ceb80073201776b31e05f24ebe2c))
* **usage:** split Cursor misc-symbol refusal into eight windows ([#895](https://github.com/thaynes43/dev-env/issues/895)) ([2828fa9](https://github.com/thaynes43/dev-env/commit/2828fa9f0deb6762461d6d31c448349f46b068fe))
* **usage:** split Cursor terminal window 6 into four labels ([#910](https://github.com/thaynes43/dev-env/issues/910)) ([7ade673](https://github.com/thaynes43/dev-env/commit/7ade6730d2bb492b0fb8e8f21c71c1770226807b))


### Bug Fixes

* **agentd:** stop a refused held launch's login window under the login lock (DESIGN-054) ([#902](https://github.com/thaynes43/dev-env/issues/902)) ([193bd78](https://github.com/thaynes43/dev-env/commit/193bd780e03a0b51b62a1c0610fa40d130f263f5))
* **auth:** show a just-expired access token as Refreshing and let rc start wait through it ([#891](https://github.com/thaynes43/dev-env/issues/891)) ([4c3c28d](https://github.com/thaynes43/dev-env/commit/4c3c28d16054ce344eb8fed03805f7667986857d))
* **deps:** update module github.com/go-jose/go-jose/v4 to v4.1.8 ([#877](https://github.com/thaynes43/dev-env/issues/877)) ([6b91c45](https://github.com/thaynes43/dev-env/commit/6b91c4584e432470b5391d5e70583cc1e016306d))
* **usage:** a failed attempt with no capture is not 'source not configured' ([#913](https://github.com/thaynes43/dev-env/issues/913)) ([cbab06b](https://github.com/thaynes43/dev-env/commit/cbab06b998316000838c8ff8cad04cd001ad6d92))
* **usage:** classify refused dot-set membership without disclosure ([#883](https://github.com/thaynes43/dev-env/issues/883)) ([ae21128](https://github.com/thaynes43/dev-env/commit/ae211287c25fa4ac99fa80a9f667f9f0bd4f1bba))
* **usage:** expose bounded scheduled acquisition failure codes ([#880](https://github.com/thaynes43/dev-env/issues/880)) ([7da5b93](https://github.com/thaynes43/dev-env/commit/7da5b93d5357ff268a4d54329a30c51cd95e73ca))
* **usage:** handle inline usage menus and preserve builtin refusals ([#881](https://github.com/thaynes43/dev-env/issues/881)) ([1322f53](https://github.com/thaynes43/dev-env/commit/1322f531f0f46b5345694686ed492e901463b32f))
* **usage:** qualify provider display and zero-counter contracts ([#882](https://github.com/thaynes43/dev-env/issues/882)) ([312c52e](https://github.com/thaynes43/dev-env/commit/312c52e4c41ab5eee5a04b7ce0b72f30e82ae669))
* **usage:** retain Claude quota history and classify terminal refusals ([1e2c814](https://github.com/thaynes43/dev-env/commit/1e2c814cd634c43f9bb387b02cedc50f88b8775c))
* **usage:** wait for finite commands to exit before cleanup ([#879](https://github.com/thaynes43/dev-env/issues/879)) ([a8a64ed](https://github.com/thaynes43/dev-env/commit/a8a64ede01cb6a11c5af2035e6ff74ab190bb060))

## [2.89.1](https://github.com/thaynes43/dev-env/compare/v2.89.0...v2.89.1) (2026-11-03)


### Bug Fixes

* **agentd:** distinguish provider diagnostics from turn failures ([#873](https://github.com/thaynes43/dev-env/issues/873)) ([c2735dd](https://github.com/thaynes43/dev-env/commit/c2735ddadafceb044d0378734d52fc904338c4f0))

## [2.89.0](https://github.com/thaynes43/dev-env/compare/v2.88.0...v2.89.0) (2026-11-03)


### Features

* **operator:** schedule supported allowance collection ([#865](https://github.com/thaynes43/dev-env/issues/865)) ([ce6edc5](https://github.com/thaynes43/dev-env/commit/ce6edc599fef4fc50a145760247561eadb3bbb00))


### Bug Fixes

* **agentd:** retain safe native protocol failure causes ([#872](https://github.com/thaynes43/dev-env/issues/872)) ([fa68dbe](https://github.com/thaynes43/dev-env/commit/fa68dbe2e1c1163a7d8a8141d920b9a2016f12ce))
* allow declared-project Claude local sessions ([#867](https://github.com/thaynes43/dev-env/issues/867)) ([9b474c6](https://github.com/thaynes43/dev-env/commit/9b474c69d9afa2bb70fa8b230f83be538eb72f80))

## [2.88.0](https://github.com/thaynes43/dev-env/compare/v2.87.0...v2.88.0) (2026-11-02)


### Features

* **operator:** qualify fresh ordinary instruction publishers ([#862](https://github.com/thaynes43/dev-env/issues/862)) ([0a500ff](https://github.com/thaynes43/dev-env/commit/0a500ff704c2a20b7ae7c8a33b1dc165385abe50))
* **usage:** collect supported account-scoped provider readings ([#864](https://github.com/thaynes43/dev-env/issues/864)) ([1272547](https://github.com/thaynes43/dev-env/commit/1272547c422d1b4bdf8b64473cbe8a2b623b52c3))

## [2.87.0](https://github.com/thaynes43/dev-env/compare/v2.86.0...v2.87.0) (2026-11-02)


### Features

* **agentd:** journal one explicit Claude RC continuation ([#857](https://github.com/thaynes43/dev-env/issues/857)) ([d477722](https://github.com/thaynes43/dev-env/commit/d4777224ebbe6172c516078d90bd5abeda44df70))
* connect aggregate transport and per-task instruction enrollment ([#850](https://github.com/thaynes43/dev-env/issues/850)) ([e5c93e4](https://github.com/thaynes43/dev-env/commit/e5c93e421bdde9e4cc75787db859f5308d6a3dcf))
* **operator:** qualify bounded rescue notification ownership ([#861](https://github.com/thaynes43/dev-env/issues/861)) ([d96e069](https://github.com/thaynes43/dev-env/commit/d96e069d430aed0907e1e81c36dc66da616d83d9))
* **operator:** qualify ordinary instruction receiver images ([#858](https://github.com/thaynes43/dev-env/issues/858)) ([59260af](https://github.com/thaynes43/dev-env/commit/59260af47f4457400983b7b1829cffc8bb0de96f))
* **operator:** serve read-only portal task claims and wire the Claims page (DESIGN-045, OP359) ([#856](https://github.com/thaynes43/dev-env/issues/856)) ([27d29af](https://github.com/thaynes43/dev-env/commit/27d29af919c470f9fe5e54be9a73102478515645))
* **portal:** add an At a glance allowance overview to Usage ([#848](https://github.com/thaynes43/dev-env/issues/848)) ([071f20c](https://github.com/thaynes43/dev-env/commit/071f20c23c1ad78d65400fca0aa5529934063653))
* **portal:** add the default-off read-only Claims page (DESIGN-045, OP359) ([#855](https://github.com/thaynes43/dev-env/issues/855)) ([b7aba1d](https://github.com/thaynes43/dev-env/commit/b7aba1d7b0fd24f24e105bd39fd736a984ba8dee))
* **portal:** show last-reported allowance apart from current (OP358) ([#853](https://github.com/thaynes43/dev-env/issues/853)) ([0a335ad](https://github.com/thaynes43/dev-env/commit/0a335ad1de54889f84fe16b4a390b4d0504e9c48))
* **retention:** add inactive collection, decisions and cleanup preflight ([#852](https://github.com/thaynes43/dev-env/issues/852)) ([db27732](https://github.com/thaynes43/dev-env/commit/db27732f206a1710f41c82b58742a07c43a3c638))
* **usage:** assemble bounded retained provider captures ([#860](https://github.com/thaynes43/dev-env/issues/860)) ([2a235bb](https://github.com/thaynes43/dev-env/commit/2a235bbc80ac5dda395465de9a9358bc9eede969))

## [2.86.0](https://github.com/thaynes43/dev-env/compare/v2.85.0...v2.86.0) (2026-11-02)


### Features

* **usage:** preserve typed display-only reset labels ([#847](https://github.com/thaynes43/dev-env/issues/847)) ([9777d84](https://github.com/thaynes43/dev-env/commit/9777d8421afd43ff7333aacb87f56559cb657db4))


### Bug Fixes

* **cursor-acp:** retain safe tool context through long sessions ([#842](https://github.com/thaynes43/dev-env/issues/842)) ([c544443](https://github.com/thaynes43/dev-env/commit/c544443ab52192bc36c1d03f17190a66b52388d0))

## [2.85.0](https://github.com/thaynes43/dev-env/compare/v2.84.1...v2.85.0) (2026-11-02)


### Features

* read the retained usage source explicitly ([#836](https://github.com/thaynes43/dev-env/issues/836)) ([577a750](https://github.com/thaynes43/dev-env/commit/577a7501bbad584f40b1190fb91c7fccfb234bab))
* **retention:** verify preservation and report HOME deadlines ([#833](https://github.com/thaynes43/dev-env/issues/833)) ([3f419a1](https://github.com/thaynes43/dev-env/commit/3f419a16d1f2f4d66acbbfe2da833a891f49bde0))

## [2.84.1](https://github.com/thaynes43/dev-env/compare/v2.84.0...v2.84.1) (2026-11-01)


### Bug Fixes

* **acp:** preserve opaque tool metadata with strict JSON and deterministic capture tests ([#832](https://github.com/thaynes43/dev-env/issues/832)) ([02a4679](https://github.com/thaynes43/dev-env/commit/02a4679fea9b8f5d356edbe3708bc78a6ca93b72))

## [2.84.0](https://github.com/thaynes43/dev-env/compare/v2.83.0...v2.84.0) (2026-11-01)


### Features

* **usage:** accept raw reports and explicitly publish the fixed source slot ([#831](https://github.com/thaynes43/dev-env/issues/831)) ([dbc9003](https://github.com/thaynes43/dev-env/commit/dbc90034eb091b9c3767f61c399b5611fcc1e9d7))
* **usage:** adapt retained raw Codex tool reports ([#828](https://github.com/thaynes43/dev-env/issues/828)) ([da77cbe](https://github.com/thaynes43/dev-env/commit/da77cbe1a238f3539359947f50bc43685aae2057))


### Bug Fixes

* **templates:** preserve pod revisions across HOME capacity changes ([#827](https://github.com/thaynes43/dev-env/issues/827)) ([9b5dff2](https://github.com/thaynes43/dev-env/commit/9b5dff23a22ed91e97c827a78f75a4b15d3796c6))

## [2.83.0](https://github.com/thaynes43/dev-env/compare/v2.82.0...v2.83.0) (2026-11-01)


### Features

* **api:** connect the default-off selected-source report route ([#821](https://github.com/thaynes43/dev-env/issues/821)) ([72bfb76](https://github.com/thaynes43/dev-env/commit/72bfb7637c7cee2685177d781f12ea71cfd17461))
* **api:** prepare dormant selected-source report transport ([#819](https://github.com/thaynes43/dev-env/issues/819)) ([3464e93](https://github.com/thaynes43/dev-env/commit/3464e930ae8f7dbef58df21d6066a8c0141d3f54))
* **operator:** prepare default-off selected usage source configuration ([#825](https://github.com/thaynes43/dev-env/issues/825)) ([7d20bf4](https://github.com/thaynes43/dev-env/commit/7d20bf472b52888bb7a923eb671e0debaaa46f21))
* **portal:** connect optional selected usage source ([#823](https://github.com/thaynes43/dev-env/issues/823)) ([9aa09b6](https://github.com/thaynes43/dev-env/commit/9aa09b6bdbf85f65bd46f544d3033373c3829e71))
* prepare default-off connected question audit metadata ([#820](https://github.com/thaynes43/dev-env/issues/820)) ([e9d29db](https://github.com/thaynes43/dev-env/commit/e9d29db28864494d083999fb2af17cccd6a01029))


### Bug Fixes

* **acp:** recover bounded tool context and preserve nested command checks ([#826](https://github.com/thaynes43/dev-env/issues/826)) ([efe4d88](https://github.com/thaynes43/dev-env/commit/efe4d886db8476d54cdda79e33206d29f16f6ce2))
* **portal:** keep unknown executor state out of in-progress sessions ([#817](https://github.com/thaynes43/dev-env/issues/817)) ([7e581c7](https://github.com/thaynes43/dev-env/commit/7e581c7555a969ea78359d85ba5ceb62cfb3e9f8))

## [2.82.0](https://github.com/thaynes43/dev-env/compare/v2.81.0...v2.82.0) (2026-11-01)


### Features

* **grants:** associate maintenance grants with corroborated task claims ([#815](https://github.com/thaynes43/dev-env/issues/815)) ([79085ea](https://github.com/thaynes43/dev-env/commit/79085eaab360fd7f4789969693c2c83472d17ae3))

## [2.81.0](https://github.com/thaynes43/dev-env/compare/v2.80.0...v2.81.0) (2026-11-01)


### Features

* **inbox:** read stored acknowledgement metadata ([#813](https://github.com/thaynes43/dev-env/issues/813)) ([eb892bf](https://github.com/thaynes43/dev-env/commit/eb892bf9e470cf851ecf29ec94c9e434f194deed))
* **mcp:** include requester claim metadata in named grant status ([#811](https://github.com/thaynes43/dev-env/issues/811)) ([f24c8e7](https://github.com/thaynes43/dev-env/commit/f24c8e7969a203473c4de26c0503b3a4fc1c9630))

## [2.80.0](https://github.com/thaynes43/dev-env/compare/v2.79.0...v2.80.0) (2026-11-01)


### Features

* **inbox:** render question metadata as an audit page ([#810](https://github.com/thaynes43/dev-env/issues/810)) ([b856bd0](https://github.com/thaynes43/dev-env/commit/b856bd02358f19688571f41b87e9bde6b39a0bcf))
* **usage:** adapt retained Codex meters as selected source reports ([#808](https://github.com/thaynes43/dev-env/issues/808)) ([0ccd54a](https://github.com/thaynes43/dev-env/commit/0ccd54ae7088d2c0a1adaed60d9dc0d067bbfc55))

## [2.79.0](https://github.com/thaynes43/dev-env/compare/v2.78.0...v2.79.0) (2026-11-01)


### Features

* **portal:** visualize provider allowance resets and reported usage ([#806](https://github.com/thaynes43/dev-env/issues/806)) ([c411ebb](https://github.com/thaynes43/dev-env/commit/c411ebb59b20ca9c4be520b0fe07c67b28ec36aa))

## [2.78.0](https://github.com/thaynes43/dev-env/compare/v2.77.0...v2.78.0) (2026-10-31)


### Features

* add default-off exact legacy delegate policy reach ([#799](https://github.com/thaynes43/dev-env/issues/799)) ([6c02ae8](https://github.com/thaynes43/dev-env/commit/6c02ae8ea61d3fe7fe0637d8c8f4a8bfbe0aa5ae))
* **apiserver:** named coordinator identity for a session (DESIGN-042 S4) ([#787](https://github.com/thaynes43/dev-env/issues/787)) ([b82e3b2](https://github.com/thaynes43/dev-env/commit/b82e3b2954d08a22abc6ed9d61039a40f3cbd1e2))
* **broker:** propose reusable 30-minute admin issuer ([#802](https://github.com/thaynes43/dev-env/issues/802)) ([bfd5143](https://github.com/thaynes43/dev-env/commit/bfd5143df7dd16fa2bde5f186c374af707fef5ef))
* **grants:** approve maintenance through attested policies (ADR-013) ([#781](https://github.com/thaynes43/dev-env/issues/781)) ([2984528](https://github.com/thaynes43/dev-env/commit/2984528d78e54f3dfd77cf12755f2f389a075dff))
* **grants:** finish attested maintenance creator eligibility (S6) ([#790](https://github.com/thaynes43/dev-env/issues/790)) ([1195633](https://github.com/thaynes43/dev-env/commit/119563303ea42b33963b19953c5b264a6b92aac9))
* **grants:** implement default-off S7 reserved decision cases ([#800](https://github.com/thaynes43/dev-env/issues/800)) ([a290233](https://github.com/thaynes43/dev-env/commit/a290233b3e45b587c151ee0e027d6d3ed529cd86))
* **grants:** integrate delegate decisions with source-only ADR acceptance ([#797](https://github.com/thaynes43/dev-env/issues/797)) ([e3576ac](https://github.com/thaynes43/dev-env/commit/e3576ac0ed27f472baea298f723d230df22cf08e))
* **grants:** integrate named Secrets and delegate decision CLI on S2 ([#798](https://github.com/thaynes43/dev-env/issues/798)) ([480261c](https://github.com/thaynes43/dev-env/commit/480261cb434d2058ac6d2bd5d34a92ebe0050553))


### Bug Fixes

* **cursor-acp:** distinguish frame failures and allow bounded large updates ([#788](https://github.com/thaynes43/dev-env/issues/788)) ([e6b9808](https://github.com/thaynes43/dev-env/commit/e6b9808e561606a3f77b44ef9e598106e445aa98))

## [2.77.0](https://github.com/thaynes43/dev-env/compare/v2.76.0...v2.77.0) (2026-10-31)


### Features

* **grants:** join maintenance grants to requester task claims ([#777](https://github.com/thaynes43/dev-env/issues/777)) ([c6606fc](https://github.com/thaynes43/dev-env/commit/c6606fc96803f94f21283dcc75fd945b7da36f80))


### Bug Fixes

* **pages:** OP324 fix round for [#768](https://github.com/thaynes43/dev-env/issues/768) (watchdog key, Invalid before Stale, skew) ([#770](https://github.com/thaynes43/dev-env/issues/770)) ([9a8fac1](https://github.com/thaynes43/dev-env/commit/9a8fac11578375116742c531b185e7fd5cc707c6))
* **pages:** OP324 join fix round (supersedes [#774](https://github.com/thaynes43/dev-env/issues/774)) ([#776](https://github.com/thaynes43/dev-env/issues/776)) ([bc89962](https://github.com/thaynes43/dev-env/commit/bc899627f63659c6e06749f754117fda942b972d))
* **pages:** resolve explicit promotion lineage (OP324) ([#778](https://github.com/thaynes43/dev-env/issues/778)) ([01f5417](https://github.com/thaynes43/dev-env/commit/01f5417bc02132cce6e5a72fed35523b33948de5))


### Performance Improvements

* **inbox:** metadata-only reply index, no reply text held per list (OP321 D1/D2) ([#771](https://github.com/thaynes43/dev-env/issues/771)) ([602f349](https://github.com/thaynes43/dev-env/commit/602f349d16b32dcba49994851b65df1e37d10bd0))

## [2.76.0](https://github.com/thaynes43/dev-env/compare/v2.75.0...v2.76.0) (2026-10-31)


### Features

* **claims:** join session and Page ownership with bounded reads ([#765](https://github.com/thaynes43/dev-env/issues/765)) ([916dc02](https://github.com/thaynes43/dev-env/commit/916dc027f22a1b6ef50f10b790e64d65cbeefdae))
* **cursor-acp:** smoke checker accepts bounded permission context (OP318) ([#763](https://github.com/thaynes43/dev-env/issues/763)) ([f8b0d06](https://github.com/thaynes43/dev-env/commit/f8b0d064948b5dfa5c00d00625554289099a69ea))
* **portal:** show a task's retained outcome after reclaim (OP326) ([#762](https://github.com/thaynes43/dev-env/issues/762)) ([fbe0c74](https://github.com/thaynes43/dev-env/commit/fbe0c7448c799d1dcf98cc4e186c769c3a92b626))


### Bug Fixes

* **agent:** sync opwork with haynes-ops a036fda0 (OP327 outage recovery) ([#764](https://github.com/thaynes43/dev-env/issues/764)) ([d0846b2](https://github.com/thaynes43/dev-env/commit/d0846b2c32411f5e0d8b0a6504d9e711d616065d))
* **inbox:** review fixes for ask/reply (supersedes [#766](https://github.com/thaynes43/dev-env/issues/766), OP321) ([#769](https://github.com/thaynes43/dev-env/issues/769)) ([7f884db](https://github.com/thaynes43/dev-env/commit/7f884db589e407068ddb2a64919239987dc14006))

## [2.75.0](https://github.com/thaynes43/dev-env/compare/v2.74.0...v2.75.0) (2026-10-31)


### Features

* **pages:** allowlist evidence origins and batch snapshots (OP316) ([#757](https://github.com/thaynes43/dev-env/issues/757)) ([724d7b9](https://github.com/thaynes43/dev-env/commit/724d7b9d1718de1cc13d016762fc973bd00aa9bd))
* **scripts:** add offline Cursor ACP smoke receipt checker (OP314) ([#751](https://github.com/thaynes43/dev-env/issues/751)) ([b60014c](https://github.com/thaynes43/dev-env/commit/b60014c9a9d3bcd7af6309a503f316f22a2935b4))
* **sessions:** retain task outcomes after pod reclaim ([#759](https://github.com/thaynes43/dev-env/issues/759)) ([03db5f4](https://github.com/thaynes43/dev-env/commit/03db5f4ff8e2d3783e52f39e4c7b239e4ee166e1))


### Bug Fixes

* count retained session usage once across portal pages ([#756](https://github.com/thaynes43/dev-env/issues/756)) ([d4c5938](https://github.com/thaynes43/dev-env/commit/d4c593815e4699e5c98cf55a77262aa91cf5f3d0))
* **cursor-acp:** expose bounded sanitized permission context ([#758](https://github.com/thaynes43/dev-env/issues/758)) ([97550f9](https://github.com/thaynes43/dev-env/commit/97550f915c0a5a38a4858c7998b00b01d5f9d256))
* **deps:** update module github.com/go-jose/go-jose/v4 to v4.1.7 ([#753](https://github.com/thaynes43/dev-env/issues/753)) ([373cb7f](https://github.com/thaynes43/dev-env/commit/373cb7f4ce9a3b3b1efdd557e1814c04ae7193bc))
* **deps:** update module github.com/google/cel-go to v0.30.0 ([#754](https://github.com/thaynes43/dev-env/issues/754)) ([80640cb](https://github.com/thaynes43/dev-env/commit/80640cb88d1fc18e3126ba6b1d1ca19cf332a4bb))
* **deps:** update module github.com/jackc/pgx/v5 to v5.12.0 ([#755](https://github.com/thaynes43/dev-env/issues/755)) ([55ff477](https://github.com/thaynes43/dev-env/commit/55ff477e9f2f12afea9f4a18aaa025c9bb22fffc))
* **portal:** fold the allowance strip on short windows ([#307](https://github.com/thaynes43/dev-env/issues/307)) ([#750](https://github.com/thaynes43/dev-env/issues/750)) ([30969a7](https://github.com/thaynes43/dev-env/commit/30969a7a642a1e5ca12c9b901158b27f56c556d1))

## [2.74.0](https://github.com/thaynes43/dev-env/compare/v2.73.1...v2.74.0) (2026-10-31)


### Features

* add source-only structured Cursor ACP client ([#747](https://github.com/thaynes43/dev-env/issues/747)) ([989c37e](https://github.com/thaynes43/dev-env/commit/989c37eb9a1f1de3423d4f8f6693d38b51fd5ef0))
* **pages:** join existing responder order and canonical claim evidence ([#746](https://github.com/thaynes43/dev-env/issues/746)) ([db73659](https://github.com/thaynes43/dev-env/commit/db7365981d72f7a2616eb76e7e7f14303d093c51))


### Bug Fixes

* **portal:** mark the selected Sessions or Tasks item ([#312](https://github.com/thaynes43/dev-env/issues/312)) ([#748](https://github.com/thaynes43/dev-env/issues/748)) ([2e2e405](https://github.com/thaynes43/dev-env/commit/2e2e4051e7e4dccc38939dcebfd8ce707d02b323))
* **portal:** refuse allowance conflicts before row filtering ([#309](https://github.com/thaynes43/dev-env/issues/309)) ([#745](https://github.com/thaynes43/dev-env/issues/745)) ([9a737b8](https://github.com/thaynes43/dev-env/commit/9a737b86d5f3e9aa56e63c0b05a31d04d3e585d2))

## [2.73.1](https://github.com/thaynes43/dev-env/compare/v2.73.0...v2.73.1) (2026-10-30)


### Bug Fixes

* **portal:** keep the top bar in place when a session is selected ([#311](https://github.com/thaynes43/dev-env/issues/311)) ([#743](https://github.com/thaynes43/dev-env/issues/743)) ([912ac81](https://github.com/thaynes43/dev-env/commit/912ac815cc481cf691327a65b88ec8e7fcd0062e))

## [2.73.0](https://github.com/thaynes43/dev-env/compare/v2.72.0...v2.73.0) (2026-10-30)


### Features

* add fixed NVIDIA utility maintenance profile ([#739](https://github.com/thaynes43/dev-env/issues/739)) ([386317b](https://github.com/thaynes43/dev-env/commit/386317b84e97817c511cc54ac9a75470f6538840))
* **controller:** add gated legacy terminal task reclaim ([#738](https://github.com/thaynes43/dev-env/issues/738)) ([f7566d8](https://github.com/thaynes43/dev-env/commit/f7566d8c4dd82af2e108233123c538f800c12d59))


### Bug Fixes

* **agentd:** recover delayed Claude rotation errors once ([#741](https://github.com/thaynes43/dev-env/issues/741)) ([96d4b42](https://github.com/thaynes43/dev-env/commit/96d4b4280842597d3f53341d602d2a6c3ebcf34c))
* guard interactive Cursor receipts and terminal input ([#737](https://github.com/thaynes43/dev-env/issues/737)) ([acaf1ae](https://github.com/thaynes43/dev-env/commit/acaf1aed0ac0debdf3ee68d048681b5dfb85773c))
* **portal:** keep the session list usable from 701 to 960px ([#306](https://github.com/thaynes43/dev-env/issues/306)) ([#742](https://github.com/thaynes43/dev-env/issues/742)) ([b07217e](https://github.com/thaynes43/dev-env/commit/b07217e8d87bff7e085d83d99854d1a4ba7d1d13))

## [2.72.0](https://github.com/thaynes43/dev-env/compare/v2.71.0...v2.72.0) (2026-10-30)


### Features

* **grants:** prepare default-off bounded maintenance task leases ([#732](https://github.com/thaynes43/dev-env/issues/732)) ([976ae2a](https://github.com/thaynes43/dev-env/commit/976ae2affc8b0687b606a028ebf7f83672c71520))
* **portal:** show honest account allowance on Sessions and Usage ([#305](https://github.com/thaynes43/dev-env/issues/305)) ([#735](https://github.com/thaynes43/dev-env/issues/735)) ([055b071](https://github.com/thaynes43/dev-env/commit/055b0718d55d13bec62d01e7f6b02ddb5ea0f546))

## [2.71.0](https://github.com/thaynes43/dev-env/compare/v2.70.1...v2.71.0) (2026-10-30)


### Features

* **cli:** add native clean-session launcher and agent question routing ([#731](https://github.com/thaynes43/dev-env/issues/731)) ([64930d0](https://github.com/thaynes43/dev-env/commit/64930d09ba09b636a5ba2d1cae0665336ce11810))
* **codex-rc:** deliver targeted host adoption and clean thread launch ([#730](https://github.com/thaynes43/dev-env/issues/730)) ([117c113](https://github.com/thaynes43/dev-env/commit/117c113b30fec8a90ff55fc34508fcd8b2174814))
* **controller:** bound terminal task pod reclaim and scope task resume ([#729](https://github.com/thaynes43/dev-env/issues/729)) ([d8f45f5](https://github.com/thaynes43/dev-env/commit/d8f45f54ad206317b070c99e67b9c2d4cd69ebfe))


### Bug Fixes

* **portal:** give a failed Tasks read a safe reason, observed time and Retry ([#725](https://github.com/thaynes43/dev-env/issues/725)) ([c603bc5](https://github.com/thaynes43/dev-env/commit/c603bc5d0d17545cabda080213e86dcaa00ae3e2))
* **portal:** give the Tasks read a deadline ([#728](https://github.com/thaynes43/dev-env/issues/728)) ([df7c27c](https://github.com/thaynes43/dev-env/commit/df7c27c6832c9aa2078f2780612f36c1e87f4515))

## [2.70.1](https://github.com/thaynes43/dev-env/compare/v2.70.0...v2.70.1) (2026-10-30)


### Bug Fixes

* **portal:** never label render time as Tasks freshness ([#722](https://github.com/thaynes43/dev-env/issues/722)) ([cf875b3](https://github.com/thaynes43/dev-env/commit/cf875b3536aa9e24e3e67e18f2e84dfc0a112864))

## [2.70.0](https://github.com/thaynes43/dev-env/compare/v2.69.0...v2.70.0) (2026-10-30)


### Features

* **operator:** default-off remote pilot image selector for one Codex remote session ([#715](https://github.com/thaynes43/dev-env/issues/715)) ([6af7f59](https://github.com/thaynes43/dev-env/commit/6af7f59ab5e15bc4a4835d9db7a9a392f8863b10))
* **watchdog:** plan from canonical OpenProject check-ins ([#714](https://github.com/thaynes43/dev-env/issues/714)) ([1176d33](https://github.com/thaynes43/dev-env/commit/1176d33245d29d173cb3d50503b59af15de3bdc3))


### Bug Fixes

* **controller:** harden UID guard configuration and replacement checks ([#710](https://github.com/thaynes43/dev-env/issues/710)) ([94b3b09](https://github.com/thaynes43/dev-env/commit/94b3b099b351a835bb3269f1cacf18da0d676384))
* **controller:** let suspend clear a pod stuck in original-home-verify ([#720](https://github.com/thaynes43/dev-env/issues/720)) ([7e5aaba](https://github.com/thaynes43/dev-env/commit/7e5aabac75081e4c35faff93d5c6885b528acd0a))
* **portal:** never label render time as Sessions freshness ([#718](https://github.com/thaynes43/dev-env/issues/718)) ([38ffdf2](https://github.com/thaynes43/dev-env/commit/38ffdf288e4376d77bfd1ee87b1f8e7ced8bec12))

## [2.69.0](https://github.com/thaynes43/dev-env/compare/v2.68.0...v2.69.0) (2026-10-30)


### Features

* **rc:** Codex project discovery over the pinned app-server protocol (3/3a) ([#691](https://github.com/thaynes43/dev-env/issues/691)) ([35bcd23](https://github.com/thaynes43/dev-env/commit/35bcd233f3adbf07aae870b4cdafe31dec35981f))
* **rc:** default-off existing-daemon thread and initial handoff ([#696](https://github.com/thaynes43/dev-env/issues/696)) ([34c1e02](https://github.com/thaynes43/dev-env/commit/34c1e02fd8f361a153d4a39ed534d021bcd90171))
* **rc:** prepare existing-daemon fresh thread creation ([#690](https://github.com/thaynes43/dev-env/issues/690)) ([e325d0c](https://github.com/thaynes43/dev-env/commit/e325d0c1ff32906cc2b4b546f177adaa901da415))


### Bug Fixes

* **agentd:** de-flake TestCoordArchiveProcessExecRunsTheRealCommand ([#692](https://github.com/thaynes43/dev-env/issues/692)) ([9a98253](https://github.com/thaynes43/dev-env/commit/9a98253e7d364a29b57e68c004f891cd0d05d86a))
* **agentd:** keep boot status honest and preserve conversation history ([#704](https://github.com/thaynes43/dev-env/issues/704)) ([9377637](https://github.com/thaynes43/dev-env/commit/9377637b8a1f253521118af6d2f934d7dbf27a3a))
* **deps:** update module golang.org/x/net to v0.62.0 ([#699](https://github.com/thaynes43/dev-env/issues/699)) ([9e67f78](https://github.com/thaynes43/dev-env/commit/9e67f784930fce14cf18082b53b8e57ca9611b87))
* guard original HOME identity during Codex remote recovery ([#706](https://github.com/thaynes43/dev-env/issues/706)) ([23163d2](https://github.com/thaynes43/dev-env/commit/23163d265013f529512324c8363f08a59ceb22a0))
* **portal:** consistent keyboard focus across views ([#707](https://github.com/thaynes43/dev-env/issues/707)) ([e815ddc](https://github.com/thaynes43/dev-env/commit/e815ddcf2b1df45df1c9c893c07e83b76dc724ef))
* **portal:** preserve aggregate login admission across replicas ([#703](https://github.com/thaynes43/dev-env/issues/703)) ([aad7340](https://github.com/thaynes43/dev-env/commit/aad7340e5e7dcee361f2146147d1e6180f02fefa))
* **portal:** QA sweep fixes across views ([#693](https://github.com/thaynes43/dev-env/issues/693)) ([3cb1913](https://github.com/thaynes43/dev-env/commit/3cb19139fad2b0e3e2d5c09c6f6ebcdaa831b615))

## [2.68.0](https://github.com/thaynes43/dev-env/compare/v2.67.0...v2.68.0) (2026-10-30)


### Features

* **asks:** add default-off expiry and keeper notifications ([#687](https://github.com/thaynes43/dev-env/issues/687)) ([8e30c74](https://github.com/thaynes43/dev-env/commit/8e30c74a004440e452a552fcdfc5d2bc7789c3db))


### Bug Fixes

* **agent-run:** correct Claude rc launch safety and observations (2a) ([#688](https://github.com/thaynes43/dev-env/issues/688)) ([866f561](https://github.com/thaynes43/dev-env/commit/866f561f40c27c7e811ef056a70ba7e622e39a77))
* **deps:** preserve Kyverno CEL pin with Go 1.27.3 ([#682](https://github.com/thaynes43/dev-env/issues/682)) ([7376940](https://github.com/thaynes43/dev-env/commit/7376940e6c80853d003eabcd8e6699806dd600fd))

## [2.67.0](https://github.com/thaynes43/dev-env/compare/v2.66.0...v2.67.0) (2026-10-29)


### Features

* **agent-run:** nonblocking asks over MCP (lane C, review fixes) ([#666](https://github.com/thaynes43/dev-env/issues/666)) ([55caf71](https://github.com/thaynes43/dev-env/commit/55caf7180a003c2e046c2d04297f5b12fb4043e7))
* **api:** store agent asks and approvals behind --enable-asks ([#668](https://github.com/thaynes43/dev-env/issues/668)) ([03c8345](https://github.com/thaynes43/dev-env/commit/03c8345e38d0f5dfdf6b02dbe0c23a969617f205))
* **api:** wire types for agent asks and approvals (Epic [#254](https://github.com/thaynes43/dev-env/issues/254) lane 0) ([#656](https://github.com/thaynes43/dev-env/issues/656)) ([7057c17](https://github.com/thaynes43/dev-env/commit/7057c175a26be645f1fa9d168ec60cdde8fb6429))
* keep Go temp files off /tmp and size session /tmp per size class (default unchanged) ([#670](https://github.com/thaynes43/dev-env/issues/670)) ([c2afa8c](https://github.com/thaynes43/dev-env/commit/c2afa8ce59cc7841f3d9f6b580d068b8e57037f9))
* **portal:** Asks board (lane D, review fixes) ([#669](https://github.com/thaynes43/dev-env/issues/669)) ([7a42438](https://github.com/thaynes43/dev-env/commit/7a4243808c1abad95dfe71bd4058e0e68f5918ff))


### Bug Fixes

* **agent:** sync opwork from haynes-ops main (complete reaches Accepted) ([#665](https://github.com/thaynes43/dev-env/issues/665)) ([2fa5269](https://github.com/thaynes43/dev-env/commit/2fa5269cd7ccf28314b3005e9ac199accd06bc9e))
* **asks:** document partial list pages and tighten two Ask tests ([#674](https://github.com/thaynes43/dev-env/issues/674)) ([a60b031](https://github.com/thaynes43/dev-env/commit/a60b031cb6f93f82a35c2cebb1065b1f733942b2))
* **deps:** update k8s.io/utils digest to ca04ba5 ([#533](https://github.com/thaynes43/dev-env/issues/533)) ([6e2231b](https://github.com/thaynes43/dev-env/commit/6e2231b28253ba399cae01e9c4da8c2c37aa3fdc))
* **renovate:** preserve pinned git-wait fixture baseline ([#673](https://github.com/thaynes43/dev-env/issues/673)) ([77b75b7](https://github.com/thaynes43/dev-env/commit/77b75b7c639d0197db2e6a878946a0b473d5f391))

## [2.66.0](https://github.com/thaynes43/dev-env/compare/v2.65.0...v2.66.0) (2026-10-29)


### Features

* **portal:** scannable Pages workspace with disabled per-alert control drafts (Phase B, v2) ([#654](https://github.com/thaynes43/dev-env/issues/654)) ([2f5990b](https://github.com/thaynes43/dev-env/commit/2f5990b10fb311a6bb8cc111d274c77ed2e887d3))
* **portal:** Tasks show owner, next action and fixture truth ([#657](https://github.com/thaynes43/dev-env/issues/657)) ([7bbbc1a](https://github.com/thaynes43/dev-env/commit/7bbbc1a2ab4491883b1d12ff776b0cb75bb3f628))


### Bug Fixes

* **portal:** natural Remote Control wording and precise action-file runbook ([#652](https://github.com/thaynes43/dev-env/issues/652)) ([18b5526](https://github.com/thaynes43/dev-env/commit/18b55268ab6ec143abe1802a9020c3e4c284582a))
* **portal:** open Claude conversation links in a new tab ([#655](https://github.com/thaynes43/dev-env/issues/655)) ([a05e453](https://github.com/thaynes43/dev-env/commit/a05e45360d821411e9def3237eb55e1b5f2ac1ba))

## [2.65.0](https://github.com/thaynes43/dev-env/compare/v2.64.1...v2.65.0) (2026-10-29)


### Features

* group current alerts and define desired page controls ([#645](https://github.com/thaynes43/dev-env/issues/645)) ([fc57dd4](https://github.com/thaynes43/dev-env/commit/fc57dd40f1bd1f5944287336c031974dbde135ae))
* **portal:** authorize send, history and launch by group, not subject ([#649](https://github.com/thaynes43/dev-env/issues/649)) ([1747a26](https://github.com/thaynes43/dev-env/commit/1747a26f0e1e25c3264c39d418d201b73b4a1cb4))


### Bug Fixes

* **portal:** make Needs attention say why and how to attend (v2) ([#650](https://github.com/thaynes43/dev-env/issues/650)) ([cbe6a8c](https://github.com/thaynes43/dev-env/commit/cbe6a8c080ceeb7133239a86c65f381efa7ac6e9))

## [2.64.1](https://github.com/thaynes43/dev-env/compare/v2.64.0...v2.64.1) (2026-10-29)


### Bug Fixes

* **portal:** shared nav for Usage/Pages and truthful Sessions read failures (v2) ([#644](https://github.com/thaynes43/dev-env/issues/644)) ([cc8555c](https://github.com/thaynes43/dev-env/commit/cc8555c8a5595cc567e406809ef90603298076a1))

## [2.64.0](https://github.com/thaynes43/dev-env/compare/v2.63.1...v2.64.0) (2026-10-29)


### Features

* add opt-in Claude statusline usage bridge ([#641](https://github.com/thaynes43/dev-env/issues/641)) ([59aa767](https://github.com/thaynes43/dev-env/commit/59aa76712435dc6c2af1a654f286b0d0efddbe4c))

## [2.63.1](https://github.com/thaynes43/dev-env/compare/v2.63.0...v2.63.1) (2026-10-29)


### Bug Fixes

* **api:** cap children per canonical agent ([#634](https://github.com/thaynes43/dev-env/issues/634)) ([57d4ef0](https://github.com/thaynes43/dev-env/commit/57d4ef0c45783b13ac54a597ce729caac2f4d2c7))
* **deps:** update kubernetes monorepo to v0.37.2 ([#638](https://github.com/thaynes43/dev-env/issues/638)) ([9f46513](https://github.com/thaynes43/dev-env/commit/9f4651350a792ab1ba84809fa8175ce84265f382))

## [2.63.0](https://github.com/thaynes43/dev-env/compare/v2.62.1...v2.63.0) (2026-10-29)


### Features

* add isolated Codex task pilot image ([#632](https://github.com/thaynes43/dev-env/issues/632)) ([ffd1ad2](https://github.com/thaynes43/dev-env/commit/ffd1ad24bb2f30c9da1d2af38b1db78a4f0efbc2))

## [2.62.1](https://github.com/thaynes43/dev-env/compare/v2.62.0...v2.62.1) (2026-10-28)


### Bug Fixes

* preserve remote sessions during automatic upgrades ([#630](https://github.com/thaynes43/dev-env/issues/630)) ([ee958cb](https://github.com/thaynes43/dev-env/commit/ee958cb230be033f7d34b4f309e35fd8bf488937))

## [2.62.0](https://github.com/thaynes43/dev-env/compare/v2.61.0...v2.62.0) (2026-10-28)


### Features

* accept passive Claude statusline usage ([#627](https://github.com/thaynes43/dev-env/issues/627)) ([10fef90](https://github.com/thaynes43/dev-env/commit/10fef90dda9a8db8b2017e2c7507d348784e4609))
* admit GPT-6.1 Terra managed tasks ([#628](https://github.com/thaynes43/dev-env/issues/628)) ([ffe96c0](https://github.com/thaynes43/dev-env/commit/ffe96c064de379ef738e4b1b99c5dcf8d1df1eb4))

## [2.61.0](https://github.com/thaynes43/dev-env/compare/v2.60.0...v2.61.0) (2026-10-28)


### Features

* add owned allowance diagnostic source ([#623](https://github.com/thaynes43/dev-env/issues/623)) ([2a5d9c1](https://github.com/thaynes43/dev-env/commit/2a5d9c1ef18f9902d5ecdb1bff95ceb9a9bd7247))
* add unified offline usage read ([#625](https://github.com/thaynes43/dev-env/issues/625)) ([5b0ea82](https://github.com/thaynes43/dev-env/commit/5b0ea820c3b91c1fa96102a406929dd0ae827739))

## [2.60.0](https://github.com/thaynes43/dev-env/compare/v2.59.0...v2.60.0) (2026-10-28)


### Features

* add fixed portal Pages source check ([#622](https://github.com/thaynes43/dev-env/issues/622)) ([4b7bb7c](https://github.com/thaynes43/dev-env/commit/4b7bb7c520e2c53106640dcb665fe06d90e29e6b))

## [2.59.0](https://github.com/thaynes43/dev-env/compare/v2.58.1...v2.59.0) (2026-10-28)


### Features

* allow Codex remote pilot image selection ([#620](https://github.com/thaynes43/dev-env/issues/620)) ([d18eb37](https://github.com/thaynes43/dev-env/commit/d18eb37fccef0429594565df246c71fdf7b668e1))

## [2.58.1](https://github.com/thaynes43/dev-env/compare/v2.58.0...v2.58.1) (2026-10-28)


### Bug Fixes

* show unknown for absent alert timestamps ([#618](https://github.com/thaynes43/dev-env/issues/618)) ([9103e2c](https://github.com/thaynes43/dev-env/commit/9103e2c02593300686624310480a4f8b694e91c0))

## [2.58.0](https://github.com/thaynes43/dev-env/compare/v2.57.0...v2.58.0) (2026-10-28)


### Features

* add guarded native allowance capture ([#616](https://github.com/thaynes43/dev-env/issues/616)) ([f595315](https://github.com/thaynes43/dev-env/commit/f5953151e3fc51d8c81dc61de9d09d9141e5c9fb))
* add read-only Pages MCP source ([#614](https://github.com/thaynes43/dev-env/issues/614)) ([e28366d](https://github.com/thaynes43/dev-env/commit/e28366d3efc108379beeecda039dc94eeaf33616))

## [2.57.0](https://github.com/thaynes43/dev-env/compare/v2.56.0...v2.57.0) (2026-10-28)


### Features

* **watchdog:** plan bounded offline owner escalation ([#612](https://github.com/thaynes43/dev-env/issues/612)) ([7c63c87](https://github.com/thaynes43/dev-env/commit/7c63c875d6db7433bfd99ed2432f2aca2f56117c))

## [2.56.0](https://github.com/thaynes43/dev-env/compare/v2.55.0...v2.56.0) (2026-10-28)


### Features

* **pages:** add bounded Gatus current-check snapshot parser ([#610](https://github.com/thaynes43/dev-env/issues/610)) ([7dcc453](https://github.com/thaynes43/dev-env/commit/7dcc453e11447c7687b181943a8f36e91a8e8b09))
* **usage:** qualify native Codex allowance reader ([#611](https://github.com/thaynes43/dev-env/issues/611)) ([c750aa8](https://github.com/thaynes43/dev-env/commit/c750aa86c10193de9c7cfa872b83a09046c3397e))

## [2.55.0](https://github.com/thaynes43/dev-env/compare/v2.54.0...v2.55.0) (2026-10-28)


### Features

* **portal:** add default-off fresh Alertmanager Pages and synthetic previews ([c3f71b1](https://github.com/thaynes43/dev-env/commit/c3f71b147d623983a5e4faa16e22be063e85de71))

## [2.54.0](https://github.com/thaynes43/dev-env/compare/v2.53.0...v2.54.0) (2026-10-28)


### Features

* **pages:** add Alertmanager snapshot lookup and HTML PoC ([#605](https://github.com/thaynes43/dev-env/issues/605)) ([f16d86b](https://github.com/thaynes43/dev-env/commit/f16d86befaa5e40e89ee9418cd2f2c05ecec785e))

## [2.53.0](https://github.com/thaynes43/dev-env/compare/v2.52.0...v2.53.0) (2026-10-28)


### Features

* **pages:** record keeper pages before sending; agent-run pages list|show (keeper pages only) ([#599](https://github.com/thaynes43/dev-env/issues/599)) ([f09ad15](https://github.com/thaynes43/dev-env/commit/f09ad150981b9315c8b09347421da832ba56db8f))
* **reminders:** provider-neutral reminders, default off (Pushover via keeper; calendar adapter fake only) ([#600](https://github.com/thaynes43/dev-env/issues/600)) ([3edf79e](https://github.com/thaynes43/dev-env/commit/3edf79efa14760b92291a4bebf042632d1ba3270))


### Bug Fixes

* **rescue:** name an interrupted bootstrap instead of NotProven ([#598](https://github.com/thaynes43/dev-env/issues/598)) ([cdb6979](https://github.com/thaynes43/dev-env/commit/cdb6979884e4d9b1a59b4f0af0a6b373e435c035))

## [2.52.0](https://github.com/thaynes43/dev-env/compare/v2.51.0...v2.52.0) (2026-10-28)


### Features

* **keeper:** default-off hw-ssh credential grants lease the shared key (D-89) ([#590](https://github.com/thaynes43/dev-env/issues/590)) ([1fded9a](https://github.com/thaynes43/dev-env/commit/1fded9aaa171c2323515ed0bf8f82b634ba1a916))
* **portal:** show measured conversation usage (Unit B m2, default off) ([#591](https://github.com/thaynes43/dev-env/issues/591)) ([80b060b](https://github.com/thaynes43/dev-env/commit/80b060b00b049c2ab984d573fe845315a2151e78))

## [2.51.0](https://github.com/thaynes43/dev-env/compare/v2.50.0...v2.51.0) (2026-10-28)


### Features

* **agentd:** measure registered interactive conversation usage (inert) ([#584](https://github.com/thaynes43/dev-env/issues/584)) ([6b5feab](https://github.com/thaynes43/dev-env/commit/6b5feaba327fc6c772804883022a8db04cb3249f))
* **broker:** default-off agent attestation for grants a policy names (D-88) ([#586](https://github.com/thaynes43/dev-env/issues/586)) ([b10f70b](https://github.com/thaynes43/dev-env/commit/b10f70ba12c20fcc681baa0c64bf2aad016752de))
* **usage:** store measured interactive conversation usage (backend, Unit B m1) ([#588](https://github.com/thaynes43/dev-env/issues/588)) ([78a5337](https://github.com/thaynes43/dev-env/commit/78a53375b6115a96e8d448f912ef356e30a5a2f2))


### Bug Fixes

* **agentrun:** attest guidance uses --no-wait; CLI test; comment ([#589](https://github.com/thaynes43/dev-env/issues/589)) ([c578c93](https://github.com/thaynes43/dev-env/commit/c578c93fbfbfb45628edf750f9308e2c50808827))

## [2.50.0](https://github.com/thaynes43/dev-env/compare/v2.49.0...v2.50.0) (2026-10-27)


### Features

* **operator:** default-off portal launch route for constrained sessions ([#580](https://github.com/thaynes43/dev-env/issues/580)) ([f11d29b](https://github.com/thaynes43/dev-env/commit/f11d29b4a0a51f39e4c2a6694b9cc93088a125e1))
* **portal:** default-off launch form backed by the operator launch route ([#582](https://github.com/thaynes43/dev-env/issues/582)) ([896466b](https://github.com/thaynes43/dev-env/commit/896466b40aa5d6cba482ab037ccee1b7a290ac76))

## [2.49.0](https://github.com/thaynes43/dev-env/compare/v2.48.0...v2.49.0) (2026-10-27)


### Features

* **portal:** open a selected agent's Remote Control session from the portal ([#578](https://github.com/thaynes43/dev-env/issues/578)) ([bb11f4a](https://github.com/thaynes43/dev-env/commit/bb11f4afb3b8fc8f5b2f4f93ff64f8cc955c6b19))

## [2.48.0](https://github.com/thaynes43/dev-env/compare/v2.47.0...v2.48.0) (2026-10-27)


### Features

* **operator:** pilot agent image for one exactly selected session (default off) ([#576](https://github.com/thaynes43/dev-env/issues/576)) ([8b854b9](https://github.com/thaynes43/dev-env/commit/8b854b94079f585dc349fcaf35d6ca6ffd9e8c6c))

## [2.47.0](https://github.com/thaynes43/dev-env/compare/v2.46.0...v2.47.0) (2026-10-27)


### Features

* **portal:** add default-off session messaging and history ([#574](https://github.com/thaynes43/dev-env/issues/574)) ([0e56c52](https://github.com/thaynes43/dev-env/commit/0e56c52063357aade9d6357a2b61b6b68ae15121))

## [2.46.0](https://github.com/thaynes43/dev-env/compare/v2.45.0...v2.46.0) (2026-10-27)


### Features

* **portal:** authorize by Authentik group membership, not a pinned subject ([#559](https://github.com/thaynes43/dev-env/issues/559)) ([b98247c](https://github.com/thaynes43/dev-env/commit/b98247cd375cb03e95d349523aa8a448c9e1e8c2))
* **portal:** drop the recovery witness and admission fence ([#560](https://github.com/thaynes43/dev-env/issues/560)) ([4139a72](https://github.com/thaynes43/dev-env/commit/4139a7271b4eafd0b6db391b1a0cc73328524321))
* **portal:** projects, working filters, task results and usage monitoring ([#568](https://github.com/thaynes43/dev-env/issues/568)) ([0134c30](https://github.com/thaynes43/dev-env/commit/0134c30c0c33e049c90d9eb1b0eb1f91e836d457))
* **portal:** show session activity and usage in the approved Agents design ([#557](https://github.com/thaynes43/dev-env/issues/557)) ([af402e5](https://github.com/thaynes43/dev-env/commit/af402e533379bddd81e9266ee80ec6c565b81f29))


### Bug Fixes

* **portal:** land the bare origin on sign-in and drop the green status color ([#561](https://github.com/thaynes43/dev-env/issues/561)) ([0effa8b](https://github.com/thaynes43/dev-env/commit/0effa8b33b9981735652770737778b36065d9de4))
* **portal:** load real OpenProject tasks, drop stub chrome, trust the CNPG CA key ([#564](https://github.com/thaynes43/dev-env/issues/564)) ([684d530](https://github.com/thaynes43/dev-env/commit/684d53061429011e3cdbe2f3fc0136c77b4fcc08))

## [2.45.0](https://github.com/thaynes43/dev-env/compare/v2.44.0...v2.45.0) (2026-10-26)


### Features

* add private on-demand usage export ([#552](https://github.com/thaynes43/dev-env/issues/552)) ([7e56810](https://github.com/thaynes43/dev-env/commit/7e56810a4f4db54f03f903612efdc27e28b2b59a))
* add usage consolidation report projector ([#551](https://github.com/thaynes43/dev-env/issues/551)) ([44383f6](https://github.com/thaynes43/dev-env/commit/44383f644ed8c7b4d73dfd0a3ece406102854d67))
* **delivery:** invoke the pinned haynes-ops guard for source-only PRs ([#546](https://github.com/thaynes43/dev-env/issues/546)) ([84991e9](https://github.com/thaynes43/dev-env/commit/84991e9f9f52f7432b119119222bffc5a1097428))
* **portal:** add fenced PostgreSQL sessions and current authorization ([#529](https://github.com/thaynes43/dev-env/issues/529)) ([d4d21ef](https://github.com/thaynes43/dev-env/commit/d4d21ef9d8f6682cabe1a45b78f5fd3726f50ef1))
* **portal:** assemble the internal read-only runtime ([#541](https://github.com/thaynes43/dev-env/issues/541)) ([fa8b1e2](https://github.com/thaynes43/dev-env/commit/fa8b1e2cf3af91e33bf0558873d70920e569751d))
* **portal:** fence sessions on their actual PostgreSQL connection ([#531](https://github.com/thaynes43/dev-env/issues/531)) ([0b14da9](https://github.com/thaynes43/dev-env/commit/0b14da986f067b9a4f1f92ad1a85667f2dfd0e1d))
* **portal:** make Attention readable on a phone ([#528](https://github.com/thaynes43/dev-env/issues/528)) ([190a815](https://github.com/thaynes43/dev-env/commit/190a8152479589be03ed282ce5808007ab97ce4c))
* **portal:** serve session summaries and project work packages ([#545](https://github.com/thaynes43/dev-env/issues/545)) ([8d655b2](https://github.com/thaynes43/dev-env/commit/8d655b212a070f6b7edd52c9ff0c69396f24070a))
* **providerallowance:** add the Story189 source contract ([#543](https://github.com/thaynes43/dev-env/issues/543)) ([edfd9c3](https://github.com/thaynes43/dev-env/commit/edfd9c3dd7bc27438f000e15a9c3dab390ab6d07))
* **trials:** check synthetic stopped handoffs offline ([#532](https://github.com/thaynes43/dev-env/issues/532)) ([2854dbe](https://github.com/thaynes43/dev-env/commit/2854dbea0ab9c06f5065c08990d5d3e9cd4cc423))


### Bug Fixes

* **agentd:** publish the TTY fixture receipt only when complete ([#544](https://github.com/thaynes43/dev-env/issues/544)) ([2da71e8](https://github.com/thaynes43/dev-env/commit/2da71e8f844ba46305433b08ca5b360e5e83d121))
* **agentd:** retain own-SA kubeconfig at zero grants ([#555](https://github.com/thaynes43/dev-env/issues/555)) ([25763f5](https://github.com/thaynes43/dev-env/commit/25763f554ed654b5cfeb8ff0fb9d0a0758a792fc))
* allow terminal outcomes of optional advisory duplicates ([#554](https://github.com/thaynes43/dev-env/issues/554)) ([7976b1a](https://github.com/thaynes43/dev-env/commit/7976b1ad1ff50aef2b2a82e639a369546821b610))
* **delivery:** isolate pinned guard execution ([#549](https://github.com/thaynes43/dev-env/issues/549)) ([44d9c27](https://github.com/thaynes43/dev-env/commit/44d9c2772fd33bc30f0bdfa784ba1df5d12da686))
* **deps:** update module github.com/go-jose/go-jose/v4 to v4.1.6 ([#535](https://github.com/thaynes43/dev-env/issues/535)) ([e279fe4](https://github.com/thaynes43/dev-env/commit/e279fe4fb60896a3d63f6f8c340b5e2e74a8e39d))
* **deps:** update module golang.org/x/time to v0.16.0 ([#537](https://github.com/thaynes43/dev-env/issues/537)) ([480e0cd](https://github.com/thaynes43/dev-env/commit/480e0cde55c7863dbc88084316ccdb0ffe0e0ae5))
* **portal:** bind work packages to canonical TaskClaim keys ([#542](https://github.com/thaynes43/dev-env/issues/542)) ([5b39ebb](https://github.com/thaynes43/dev-env/commit/5b39ebb13f3651c8aa741a2b4358bc1eecf6dd30))
* **portal:** enforce page and JSON reader contracts ([#550](https://github.com/thaynes43/dev-env/issues/550)) ([3221ca7](https://github.com/thaynes43/dev-env/commit/3221ca79f4d7fddf73b0cfafc71a24de28f13663))

## [2.44.0](https://github.com/thaynes43/dev-env/compare/v2.43.0...v2.44.0) (2026-10-23)


### Features

* **portal:** add fixture-backed Go read boundary and mobile preview ([#526](https://github.com/thaynes43/dev-env/issues/526)) ([cb28f25](https://github.com/thaynes43/dev-env/commit/cb28f252b1504c69d9b2d369a7551c6cfbb12176))
* **portal:** add source-only OIDC sessions and fail-closed assembly ([#527](https://github.com/thaynes43/dev-env/issues/527)) ([8b19240](https://github.com/thaynes43/dev-env/commit/8b192402b8ec4b564ccab0ee1b9dfdb001f7f213))
* **portal:** record security contract and add offline Attention preview ([#525](https://github.com/thaynes43/dev-env/issues/525)) ([597e2cb](https://github.com/thaynes43/dev-env/commit/597e2cb2fb56a7ce81e055d5f0ed601de126c6ce))
* **workflow:** add an offline coordinator handoff checker ([#524](https://github.com/thaynes43/dev-env/issues/524)) ([259484b](https://github.com/thaynes43/dev-env/commit/259484b625c72f39a9e93c45b937c825bd3ede28))


### Bug Fixes

* **deps:** update module github.com/google/cel-go to v0.32.0 ([#522](https://github.com/thaynes43/dev-env/issues/522)) ([380a759](https://github.com/thaynes43/dev-env/commit/380a759d947faf1131653867cdecf4b7ade878f5))

## [2.43.0](https://github.com/thaynes43/dev-env/compare/v2.42.0...v2.43.0) (2026-10-23)


### Features

* **maintenance:** add offline upgrade-shepherd correlation check ([#520](https://github.com/thaynes43/dev-env/issues/520)) ([b972bcc](https://github.com/thaynes43/dev-env/commit/b972bccfb48fa1c10a30ee6785a3f5ef161a56bc))

## [2.42.0](https://github.com/thaynes43/dev-env/compare/v2.41.0...v2.42.0) (2026-10-23)


### Features

* **usage:** capture direct-child receipts on the parent ([#517](https://github.com/thaynes43/dev-env/issues/517)) ([09ab4ee](https://github.com/thaynes43/dev-env/commit/09ab4ee9510dff21c7964a2807062da60d613962))

## [2.41.0](https://github.com/thaynes43/dev-env/compare/v2.40.0...v2.41.0) (2026-10-23)


### Features

* **fleet:** report bound Pod resource specs on opt-in ([#514](https://github.com/thaynes43/dev-env/issues/514)) ([5437434](https://github.com/thaynes43/dev-env/commit/5437434bdbd9d2a574e936d901d3b3b6ddd3067d))

## [2.40.0](https://github.com/thaynes43/dev-env/compare/v2.39.1...v2.40.0) (2026-10-22)


### Features

* expose read-only standby observation metrics ([#512](https://github.com/thaynes43/dev-env/issues/512)) ([ebc5111](https://github.com/thaynes43/dev-env/commit/ebc51111f0d5c10bcf32f94c74963661c2ce0a45))

## [2.39.1](https://github.com/thaynes43/dev-env/compare/v2.39.0...v2.39.1) (2026-10-22)


### Bug Fixes

* **keeper:** a bad notice flag disables notices instead of stopping the keeper ([#505](https://github.com/thaynes43/dev-env/issues/505)) ([4ebf457](https://github.com/thaynes43/dev-env/commit/4ebf457764e9ccdf7d1651671aa70a221d245936))

## [2.39.0](https://github.com/thaynes43/dev-env/compare/v2.38.3...v2.39.0) (2026-10-20)


### Features

* **keeper:** login lapse gauges, lapse date in auth status, and keeper Pushover notices ([#495](https://github.com/thaynes43/dev-env/issues/495)) ([0d2691d](https://github.com/thaynes43/dev-env/commit/0d2691d58bdb6684c174714957448bc8d2432595))

## [2.38.3](https://github.com/thaynes43/dev-env/compare/v2.38.2...v2.38.3) (2026-10-20)


### Bug Fixes

* **standby:** an agent report made while agentd boots is not an ended agent ([#489](https://github.com/thaynes43/dev-env/issues/489)) ([9a70ff9](https://github.com/thaynes43/dev-env/commit/9a70ff96a40203c718daa326f47b7ed5ee07abbe))

## [2.38.2](https://github.com/thaynes43/dev-env/compare/v2.38.1...v2.38.2) (2026-10-20)


### Bug Fixes

* **agentd:** one login lock per pod so a second ceremony cannot start ([#443](https://github.com/thaynes43/dev-env/issues/443) D1) ([#485](https://github.com/thaynes43/dev-env/issues/485)) ([73d050f](https://github.com/thaynes43/dev-env/commit/73d050f9eb7359eeb1c7db891847d83d67918cdd))

## [2.38.1](https://github.com/thaynes43/dev-env/compare/v2.38.0...v2.38.1) (2026-10-20)


### Bug Fixes

* **apiserver:** cancel a Claude keeper-login ceremony with a fixed abandon command (agentd claude-login-abandon) ([#483](https://github.com/thaynes43/dev-env/issues/483)) ([ed156f0](https://github.com/thaynes43/dev-env/commit/ed156f0195854956f004cd883e01d7d4061f0998))
* **keeper:** accept PVE's string-typed create response and log ambiguous mints ([#481](https://github.com/thaynes43/dev-env/issues/481)) ([a04bcdf](https://github.com/thaynes43/dev-env/commit/a04bcdfe0e9ddaa943726e028c173da621c18bd6))
* **standby:** no second standby while the first drains for a revision move ([#480](https://github.com/thaynes43/dev-env/issues/480)) ([080e7b5](https://github.com/thaynes43/dev-env/commit/080e7b553c3f46508551ccacc00f2817a451e0be))

## [2.38.0](https://github.com/thaynes43/dev-env/compare/v2.37.0...v2.38.0) (2026-10-20)


### Features

* **apiserver:** renew the keeper login from a workbench session (agent-run keeper-login) ([#475](https://github.com/thaynes43/dev-env/issues/475)) ([fe48aa1](https://github.com/thaynes43/dev-env/commit/fe48aa1e95353e3a79da815d1c8dbbf86ada8fe7))


### Bug Fixes

* **agentd:** abandon a stalled clone so the retry runs instead of leaving staging ([#478](https://github.com/thaynes43/dev-env/issues/478)) ([33fb2ec](https://github.com/thaynes43/dev-env/commit/33fb2ec20cfe0b886ed8a3aa1623e0856356aea4))
* **agentd:** recognise the real Claude CLI 401 in the continue classifier ([#473](https://github.com/thaynes43/dev-env/issues/473)) ([ed9f15e](https://github.com/thaynes43/dev-env/commit/ed9f15ebcb4dcfcfe1839f4cc5c87ee9bbadce48))
* **apiserver:** accept a workbench session on the coordination routes ([#472](https://github.com/thaynes43/dev-env/issues/472)) ([b820538](https://github.com/thaynes43/dev-env/commit/b8205387ac50611c6b424cb9ec48c27ab5ab5a3c))
* **keeper:** offer only the pinned SSH host-key algorithms per target ([#474](https://github.com/thaynes43/dev-env/issues/474)) ([ebe2da6](https://github.com/thaynes43/dev-env/commit/ebe2da6b4b20ca8186c9dbeb6f3321d0ad633130))

## [2.37.0](https://github.com/thaynes43/dev-env/compare/v2.36.0...v2.37.0) (2026-10-19)


### Features

* **agentd:** report the served model for Codex tasks ([#465](https://github.com/thaynes43/dev-env/issues/465)) ([dd6d289](https://github.com/thaynes43/dev-env/commit/dd6d2895227d2c2d4391330fe6d54f34aa6e9ebc))
* **operator:** keep one standby remote Claude session ready (default off) ([#466](https://github.com/thaynes43/dev-env/issues/466)) ([123bedc](https://github.com/thaynes43/dev-env/commit/123bedc22e213bddce406108c6c3a120d53b8ee8))


### Bug Fixes

* **apiserver:** let a workbench session create a Codex host ([#467](https://github.com/thaynes43/dev-env/issues/467)) ([f908dd6](https://github.com/thaynes43/dev-env/commit/f908dd643e999ec99a6af6aa34f93cdf290ed606))

## [2.36.0](https://github.com/thaynes43/dev-env/compare/v2.35.1...v2.36.0) (2026-10-19)


### Features

* **agent-run:** auth status for the shared Claude and Codex logins ([#461](https://github.com/thaynes43/dev-env/issues/461)) ([b56f45d](https://github.com/thaynes43/dev-env/commit/b56f45d413602d4038863e6651b59ba51552eb0d))
* v2 workbench identity for coordinator sessions ([#462](https://github.com/thaynes43/dev-env/issues/462)) ([aed438d](https://github.com/thaynes43/dev-env/commit/aed438da78b0db8f4399b94fa55f6fea9034aa57))

## [2.35.1](https://github.com/thaynes43/dev-env/compare/v2.35.0...v2.35.1) (2026-10-19)


### Bug Fixes

* let idle remote sessions drain onto a new agent image ([#459](https://github.com/thaynes43/dev-env/issues/459)) ([dadd77e](https://github.com/thaynes43/dev-env/commit/dadd77ebe1b8b9c1ce0ad80411728020c035d7a9))

## [2.35.0](https://github.com/thaynes43/dev-env/compare/v2.34.0...v2.35.0) (2026-10-19)


### Features

* Codex remote sessions on v2 with phone pairing ([#457](https://github.com/thaynes43/dev-env/issues/457)) ([76ade7a](https://github.com/thaynes43/dev-env/commit/76ade7a4194f2495cbf31efd1c63c34fafb42b63))

## [2.34.0](https://github.com/thaynes43/dev-env/compare/v2.33.0...v2.34.0) (2026-10-19)


### Features

* **keeper:** adopt a fresh Claude login into the keeper journal ([#455](https://github.com/thaynes43/dev-env/issues/455)) ([3aa45d1](https://github.com/thaynes43/dev-env/commit/3aa45d104bf65ab5c79dab7fb36afb5f0994e3ee))

## [2.33.0](https://github.com/thaynes43/dev-env/compare/v2.32.0...v2.33.0) (2026-10-19)


### Features

* **agent:** bake the opwork OpenProject backlog CLI into the agent image ([#454](https://github.com/thaynes43/dev-env/issues/454)) ([a72ec00](https://github.com/thaynes43/dev-env/commit/a72ec00b1a9058123a70d03e91248d15d6bf9ea3))
* **agentd:** send one continue after a revoked-token turn once a new Claude generation lands ([#449](https://github.com/thaynes43/dev-env/issues/449)) ([5dfbbb9](https://github.com/thaynes43/dev-env/commit/5dfbbb9dab35e98f3330371644e517254b408395))
* **keeper:** Claude login transport, journal and access-only publisher ([#450](https://github.com/thaynes43/dev-env/issues/450)) ([0be3eea](https://github.com/thaynes43/dev-env/commit/0be3eea5315523b3a43c3f78ebaad4359e47c21a))
* **keeper:** keep the shared Claude login fresh behind --enable-claude-auth ([#452](https://github.com/thaynes43/dev-env/issues/452)) ([7936a4d](https://github.com/thaynes43/dev-env/commit/7936a4dff8b65a25e551132fcb37ea95031380a1))


### Bug Fixes

* **controller:** only task sessions get private-history retention so interactive sessions can suspend ([#453](https://github.com/thaynes43/dev-env/issues/453)) ([467f6bb](https://github.com/thaynes43/dev-env/commit/467f6bbabf9c4366f9afffb0fc4fb5dfca0b46ed))

## [2.32.0](https://github.com/thaynes43/dev-env/compare/v2.31.0...v2.32.0) (2026-10-19)


### Features

* **agentd:** consume the keeper's Claude live-credential projection ([#446](https://github.com/thaynes43/dev-env/issues/446)) ([1d8691f](https://github.com/thaynes43/dev-env/commit/1d8691f7bc9b5499df30145034861f004547fc54))


### Bug Fixes

* treat claude-haiku-5-5 as the latest Haiku with effort support ([#447](https://github.com/thaynes43/dev-env/issues/447)) ([957c400](https://github.com/thaynes43/dev-env/commit/957c400dd37bfde2d710bdb425eff199b18be78a))

## [2.31.0](https://github.com/thaynes43/dev-env/compare/v2.30.7...v2.31.0) (2026-10-19)


### Features

* v2 remote mode on a pod-owned Claude login (interim) ([#443](https://github.com/thaynes43/dev-env/issues/443)) ([6adc588](https://github.com/thaynes43/dev-env/commit/6adc588d2e5ba4a11d2031aca4e8840bd064f0b5))

## [2.30.7](https://github.com/thaynes43/dev-env/compare/v2.30.6...v2.30.7) (2026-10-19)


### Bug Fixes

* preserve fresh owned authority during operator replacement ([#440](https://github.com/thaynes43/dev-env/issues/440)) ([4d81c4b](https://github.com/thaynes43/dev-env/commit/4d81c4b1d32e4930181dfa1666f4e4ca5b1cc0d6))

## [2.30.6](https://github.com/thaynes43/dev-env/compare/v2.30.5...v2.30.6) (2026-10-19)


### Bug Fixes

* **agentd:** compose owned authority and native operation deadlines ([#438](https://github.com/thaynes43/dev-env/issues/438)) ([a4e623e](https://github.com/thaynes43/dev-env/commit/a4e623ebe63e05f6b363e57a28f82d7ebc5eaa12))

## [2.30.5](https://github.com/thaynes43/dev-env/compare/v2.30.4...v2.30.5) (2026-10-19)


### Bug Fixes

* **native:** allow bounded cold-catalog owner acknowledgement ([#436](https://github.com/thaynes43/dev-env/issues/436)) ([65b2b16](https://github.com/thaynes43/dev-env/commit/65b2b1627905549fccbde9f9d1fe08d26e549297))

## [2.30.4](https://github.com/thaynes43/dev-env/compare/v2.30.3...v2.30.4) (2026-10-19)


### Bug Fixes

* **agentd:** consume complete evidence requests before reply ([#434](https://github.com/thaynes43/dev-env/issues/434)) ([239d968](https://github.com/thaynes43/dev-env/commit/239d96800f14a49ab7cd0776add07be2f257da2a))

## [2.30.3](https://github.com/thaynes43/dev-env/compare/v2.30.2...v2.30.3) (2026-10-19)


### Bug Fixes

* honor existing owned admission request budget ([#432](https://github.com/thaynes43/dev-env/issues/432)) ([84baa90](https://github.com/thaynes43/dev-env/commit/84baa90ad7f84e75afd7b56f628c5c28f0eb4860))

## [2.30.2](https://github.com/thaynes43/dev-env/compare/v2.30.1...v2.30.2) (2026-10-19)


### Bug Fixes

* **operator:** wait for initial owned Pod readiness before admission ([#428](https://github.com/thaynes43/dev-env/issues/428)) ([bfacc9b](https://github.com/thaynes43/dev-env/commit/bfacc9b34b09467696827c1786e9baffbe75f84b))
* retain owned-root refusal stages without weakening proof ([#431](https://github.com/thaynes43/dev-env/issues/431)) ([7628f42](https://github.com/thaynes43/dev-env/commit/7628f4298db3e9d1bde621da8c2e04c5f262a621))

## [2.30.1](https://github.com/thaynes43/dev-env/compare/v2.30.0...v2.30.1) (2026-10-19)


### Bug Fixes

* enable trusted owner control for guarded native sessions ([#426](https://github.com/thaynes43/dev-env/issues/426)) ([513cd3b](https://github.com/thaynes43/dev-env/commit/513cd3bc63c29e3ad5e8a233059200aeedf4d548))

## [2.30.0](https://github.com/thaynes43/dev-env/compare/v2.29.5...v2.30.0) (2026-10-18)


### Features

* **budget:** authenticate owned Codex root lifecycle ([#423](https://github.com/thaynes43/dev-env/issues/423)) ([4802b3e](https://github.com/thaynes43/dev-env/commit/4802b3ee1fd2d09d91e26563da024dd416154d3a))
* **budget:** prepare owned HOME and one owner continuation ([#425](https://github.com/thaynes43/dev-env/issues/425)) ([598f60b](https://github.com/thaynes43/dev-env/commit/598f60bece90117ae394d79a17b0a5559de35ead))
* **budget:** run finite private tasks with retained stop proof ([#422](https://github.com/thaynes43/dev-env/issues/422)) ([2b24c79](https://github.com/thaynes43/dev-env/commit/2b24c7934918b5bb61d1509c61f44ea9c2848e44))
* **cli:** create and inspect assigned task budgets ([#421](https://github.com/thaynes43/dev-env/issues/421)) ([e6035b2](https://github.com/thaynes43/dev-env/commit/e6035b2a3da58b60529bd931d73a01015e259b52))


### Bug Fixes

* **budget:** authenticate owned root through CRI exit status ([#424](https://github.com/thaynes43/dev-env/issues/424)) ([82c9416](https://github.com/thaynes43/dev-env/commit/82c94167fedbc8eb8dfc945a61a44fc9221a42c9))
* repair retention and grant integration boundaries ([#419](https://github.com/thaynes43/dev-env/issues/419)) ([a353373](https://github.com/thaynes43/dev-env/commit/a3533739bdee22870612dbd2be1bedd2a352981c))
* **trials:** retain pilot log capture after executor stop ([#370](https://github.com/thaynes43/dev-env/issues/370)) ([60c4e38](https://github.com/thaynes43/dev-env/commit/60c4e38c507c21d5fce64c51d0decc4b56362996))

## [2.29.5](https://github.com/thaynes43/dev-env/compare/v2.29.4...v2.29.5) (2026-10-17)


### Bug Fixes

* **agentd:** expose configured model and effort in ctl status ([#367](https://github.com/thaynes43/dev-env/issues/367)) ([5d44d12](https://github.com/thaynes43/dev-env/commit/5d44d12a55e37211f29d094370efc03911ba5e29))
* **pilot:** accept direct task-claim stdout in the rendezvous gate ([#366](https://github.com/thaynes43/dev-env/issues/366)) ([b8a0873](https://github.com/thaynes43/dev-env/commit/b8a0873343d3e7d88666bba6d2133ee222522f48))
* **pilot:** fix claim receipt exit 125 offline path ([#362](https://github.com/thaynes43/dev-env/issues/362)) ([e2be494](https://github.com/thaynes43/dev-env/commit/e2be49403871d742c82cf6404e2e139b9728e6d2))

## [2.29.4](https://github.com/thaynes43/dev-env/compare/v2.29.3...v2.29.4) (2026-10-17)


### Bug Fixes

* **pilot:** accept the installed heartbeat cadence in the rendezvous gate ([#358](https://github.com/thaynes43/dev-env/issues/358)) ([a7c8e60](https://github.com/thaynes43/dev-env/commit/a7c8e6096433d5464aa20ddb50b4ad45e2b091c6))
* **pilot:** run sealed coordination tests on gpt-6-luna ([#360](https://github.com/thaynes43/dev-env/issues/360)) ([e4350bc](https://github.com/thaynes43/dev-env/commit/e4350bc5eb7bf474a2e6673441fe33675532be69))

## [2.29.3](https://github.com/thaynes43/dev-env/compare/v2.29.2...v2.29.3) (2026-10-16)


### Bug Fixes

* **pilot:** bound rendezvous and dispatch peer without a model handoff ([#354](https://github.com/thaynes43/dev-env/issues/354)) ([df32cab](https://github.com/thaynes43/dev-env/commit/df32cabbad2c9afd1b95f3c8037d44140690b5d3))

## [2.29.2](https://github.com/thaynes43/dev-env/compare/v2.29.1...v2.29.2) (2026-10-16)


### Bug Fixes

* retain independent sealed pilot cohort identities ([#351](https://github.com/thaynes43/dev-env/issues/351)) ([6910dec](https://github.com/thaynes43/dev-env/commit/6910decc5279cb3d320e749418cac25fd13f85f1))

## [2.29.1](https://github.com/thaynes43/dev-env/compare/v2.29.0...v2.29.1) (2026-10-16)


### Bug Fixes

* validate sealed pilots against schema before launch ([#348](https://github.com/thaynes43/dev-env/issues/348)) ([5d17250](https://github.com/thaynes43/dev-env/commit/5d172507bceba1d1b115b1584926c16e94901fe5))

## [2.29.0](https://github.com/thaynes43/dev-env/compare/v2.28.0...v2.29.0) (2026-10-16)


### Features

* add bounded in-session task-claim client ([#340](https://github.com/thaynes43/dev-env/issues/340)) ([f7025ea](https://github.com/thaynes43/dev-env/commit/f7025eacc49465925bf78955f6455f0ab91cf459))
* add coordination archive shelf client ([#299](https://github.com/thaynes43/dev-env/issues/299)) ([b1fc8ca](https://github.com/thaynes43/dev-env/commit/b1fc8caf044778a6e71406d9a3a419635362b628))
* add coordination retention bulk lookup ([#301](https://github.com/thaynes43/dev-env/issues/301)) ([baa95b2](https://github.com/thaynes43/dev-env/commit/baa95b2025d6a93cfbf304c8e0a9801bd094422d))
* add coordination retention rule summaries ([#300](https://github.com/thaynes43/dev-env/issues/300)) ([7763470](https://github.com/thaynes43/dev-env/commit/7763470738dca53a489b24d4ec6aa63a7ca6dd4b))
* add published context archive fallback ([#302](https://github.com/thaynes43/dev-env/issues/302)) ([b8c81aa](https://github.com/thaynes43/dev-env/commit/b8c81aa9b25c19b638bd66d5bd88dbdcfab43bea))
* **agentd:** add coordination archive CLI round-trip ([#286](https://github.com/thaynes43/dev-env/issues/286)) ([ae82d95](https://github.com/thaynes43/dev-env/commit/ae82d9531463bd80ed947cea9b3577ef2d15e029))
* **agentd:** add paged coordination archive list ([#297](https://github.com/thaynes43/dev-env/issues/297)) ([f2f49f8](https://github.com/thaynes43/dev-env/commit/f2f49f85ecb15dfa4c3743d78649462f40387060))
* **agentd:** add verified UID-first archive item lookup ([#324](https://github.com/thaynes43/dev-env/issues/324)) ([1b8cc27](https://github.com/thaynes43/dev-env/commit/1b8cc27997932d4474dcca21fcb1bdd3ba076a67))
* **agentd:** clean stale coordination staging ([#296](https://github.com/thaynes43/dev-env/issues/296)) ([d6c5777](https://github.com/thaynes43/dev-env/commit/d6c5777cd65a217e936a9aab1cd6f257d7f879a9))
* **agentd:** discover unmarked coordination archive revisions ([#287](https://github.com/thaynes43/dev-env/issues/287)) ([42cd82d](https://github.com/thaynes43/dev-env/commit/42cd82da46646c26eee6aa0d57008fa71c09abd5))
* **agentd:** guard coordination archive shelf startup ([#298](https://github.com/thaynes43/dev-env/issues/298)) ([272e9be](https://github.com/thaynes43/dev-env/commit/272e9be3e6178f1eead410f537866f0ff84b166c))
* **agentd:** journal coordination archive grace transitions ([#288](https://github.com/thaynes43/dev-env/issues/288)) ([a2d2f2c](https://github.com/thaynes43/dev-env/commit/a2d2f2ca384d026a0c9cb6a3580688624b93a6cb))
* **agentd:** publish and repair immutable coordination indices ([#285](https://github.com/thaynes43/dev-env/issues/285)) ([9f5e71f](https://github.com/thaynes43/dev-env/commit/9f5e71fb17ddb2d6ee6f1d91a194b45aebc70589))
* **agentd:** select verified coordination archive revisions by recorded time ([#289](https://github.com/thaynes43/dev-env/issues/289)) ([8bba7b6](https://github.com/thaynes43/dev-env/commit/8bba7b66fe5635434e11837cbb843f1c9e025492))
* **agentd:** store verified coordination archive revisions ([#283](https://github.com/thaynes43/dev-env/issues/283)) ([cf91ef4](https://github.com/thaynes43/dev-env/commit/cf91ef4e94f8de5da7e78c42a335a228209e5b7f))
* **agentd:** verify bounded coordination archive objects ([#281](https://github.com/thaynes43/dev-env/issues/281)) ([4e67b87](https://github.com/thaynes43/dev-env/commit/4e67b87f03db48fb60948937c5273f6f03b57e92))
* **apiserver:** list archived TaskClaim metadata ([#312](https://github.com/thaynes43/dev-env/issues/312)) ([3d0a18e](https://github.com/thaynes43/dev-env/commit/3d0a18e85a39540c9c689abb253a4974cb6be39f))
* **apiserver:** list scoped archived inbox metadata ([#314](https://github.com/thaynes43/dev-env/issues/314)) ([f362fad](https://github.com/thaynes43/dev-env/commit/f362fad1af31b43e5182c1a3bf40917e83dae8f0))
* **apiserver:** read archived inbox messages after live miss ([#316](https://github.com/thaynes43/dev-env/issues/316)) ([51f8e39](https://github.com/thaynes43/dev-env/commit/51f8e3912ecef646980e429557a2eb7ce875227d))
* **apiserver:** read archived TaskClaims by optional UID ([#330](https://github.com/thaynes43/dev-env/issues/330)) ([47d7c9b](https://github.com/thaynes43/dev-env/commit/47d7c9b709fee696e11b63117d7a34cdba89680d))
* **apiserver:** read verified archived inbox acknowledgements ([#322](https://github.com/thaynes43/dev-env/issues/322)) ([862f7a4](https://github.com/thaynes43/dev-env/commit/862f7a4930f0d2d0274ffc5ac96750a8f311bac6))
* **coordination:** expose archive item reads through CLI and shelf ([#328](https://github.com/thaynes43/dev-env/issues/328)) ([504b1c5](https://github.com/thaynes43/dev-env/commit/504b1c5b12b8195347053667a61f0a38d52d597e))
* define offline Cursor control contracts ([#308](https://github.com/thaynes43/dev-env/issues/308)) ([a70c45c](https://github.com/thaynes43/dev-env/commit/a70c45c4f0d1aebeddbb6f238427e77bd3555c24))
* define offline Ollama candidate preflight ([#307](https://github.com/thaynes43/dev-env/issues/307)) ([19615e9](https://github.com/thaynes43/dev-env/commit/19615e97cd80c15be1ff94e2c88f7fa6f30264cf))
* list archived published contexts ([#306](https://github.com/thaynes43/dev-env/issues/306)) ([5957708](https://github.com/thaynes43/dev-env/commit/5957708fc0c719db09b6051fb4a3de5ce61f8910))
* **operator:** wire default-off coordination archive reads ([#334](https://github.com/thaynes43/dev-env/issues/334)) ([e25c8f3](https://github.com/thaynes43/dev-env/commit/e25c8f36e9a54f0390fe5ba0ec03c2f308cc0e46))
* retain truthful coordination eligibility observations ([#336](https://github.com/thaynes43/dev-env/issues/336)) ([a4f950e](https://github.com/thaynes43/dev-env/commit/a4f950e0b24425a8553045c67409e53f686b5e1d))
* seal and expire a two-session private pilot ([#345](https://github.com/thaynes43/dev-env/issues/345)) ([c1c84e5](https://github.com/thaynes43/dev-env/commit/c1c84e52d2da5b608ebd56086d1caf99cbbd86b3))


### Bug Fixes

* **apiserver:** confirm archived inbox acknowledgement retries ([#326](https://github.com/thaynes43/dev-env/issues/326)) ([3020772](https://github.com/thaynes43/dev-env/commit/30207728900ccf2b5cc713a6605d258b991bc729))
* **coordarchive:** use first time for default latest get ([#310](https://github.com/thaynes43/dev-env/issues/310)) ([900fc02](https://github.com/thaynes43/dev-env/commit/900fc02236d71b8f140c1bb9089bc63d6561f783))
* **coordination:** clarify lifetime and live project record bounds ([#318](https://github.com/thaynes43/dev-env/issues/318)) ([51c0256](https://github.com/thaynes43/dev-env/commit/51c0256fa4de9e9f02358374c905800196260a0f))

## [2.28.0](https://github.com/thaynes43/dev-env/compare/v2.27.0...v2.28.0) (2026-10-14)


### Features

* **h7:** isolate corrected Mac metadata checker ([#267](https://github.com/thaynes43/dev-env/issues/267)) ([dad78a3](https://github.com/thaynes43/dev-env/commit/dad78a3958867a4f7260624dc7932d402927a67a))
* **h7:** prepare fixed owner-gated history-PV Retain client ([#269](https://github.com/thaynes43/dev-env/issues/269)) ([789f2b4](https://github.com/thaynes43/dev-env/commit/789f2b499930dadf2cf02a440b56a20d224ae9b8))


### Bug Fixes

* prepare H7 resource measurements and preserve v1 access ([#262](https://github.com/thaynes43/dev-env/issues/262)) ([01c6bc9](https://github.com/thaynes43/dev-env/commit/01c6bc99bc377771c4c43223c311974c0804bf0e))
* share archived history with existing trusted agents ([#273](https://github.com/thaynes43/dev-env/issues/273)) ([1e17919](https://github.com/thaynes43/dev-env/commit/1e179198114b465dee81d4ab0ce69168bf0bea62))

## [2.27.0](https://github.com/thaynes43/dev-env/compare/v2.26.0...v2.27.0) (2026-10-13)


### Features

* archived-history reads and the guarded HOME delete, off (DESIGN-025 H6) ([#254](https://github.com/thaynes43/dev-env/issues/254)) ([2221b83](https://github.com/thaynes43/dev-env/commit/2221b834dab857abe251e228d24d4d85cec4391e))
* **operator:** HOME expiry up to Archived (DESIGN-025 H5) ([#251](https://github.com/thaynes43/dev-env/issues/251)) ([a3091af](https://github.com/thaynes43/dev-env/commit/a3091af279f9e495badac2b0a72aac99cc1690e2))

## [2.26.0](https://github.com/thaynes43/dev-env/compare/v2.25.0...v2.26.0) (2026-10-13)


### Features

* **agentd:** history export and archive (DESIGN-025 H4) ([#246](https://github.com/thaynes43/dev-env/issues/246)) ([20c710f](https://github.com/thaynes43/dev-env/commit/20c710fe21350db0ce0fde64accf12e40c5413d5))
* **operator:** stop request for reaped private executors (DESIGN-025 H3) ([#244](https://github.com/thaynes43/dev-env/issues/244)) ([944c1f5](https://github.com/thaynes43/dev-env/commit/944c1f54d6215a72c2f085d6cfe4e0a9c361503e))
* **usage:** provider-reported served model, usage and cost ([#176](https://github.com/thaynes43/dev-env/issues/176)) ([#245](https://github.com/thaynes43/dev-env/issues/245)) ([02a586b](https://github.com/thaynes43/dev-env/commit/02a586bae799fa2d3a480424e101562800884ec2))

## [2.25.0](https://github.com/thaynes43/dev-env/compare/v2.24.1...v2.25.0) (2026-10-12)


### Features

* **agentd:** closed-set reason codes for private catalog bootstrap ([#239](https://github.com/thaynes43/dev-env/issues/239)) ([388444d](https://github.com/thaynes43/dev-env/commit/388444db0b00a5bed43fe513613e2ec2f5f7dfa3))
* durable private executor terminal record (DESIGN-025 H1) ([#236](https://github.com/thaynes43/dev-env/issues/236)) ([ca58acd](https://github.com/thaynes43/dev-env/commit/ca58acdeec02f0203649beae669a979fdaff2586))


### Bug Fixes

* **agentd:** accept tracked symlinks in the clean-checkout proof ([#237](https://github.com/thaynes43/dev-env/issues/237)) ([7367fa1](https://github.com/thaynes43/dev-env/commit/7367fa1fb3631c2f46cedd8234f8d5cb6e803278))

## [2.24.1](https://github.com/thaynes43/dev-env/compare/v2.24.0...v2.24.1) (2026-10-12)


### Bug Fixes

* **agentd:** recover an interrupted private project-root advance ([#220](https://github.com/thaynes43/dev-env/issues/220)) ([81ba6f6](https://github.com/thaynes43/dev-env/commit/81ba6f6af54deae79ef1e89b136cad8f3eb2efea))
* **agentd:** task source record, explicit refmap, resume after identity drift, staged task clone ([#225](https://github.com/thaynes43/dev-env/issues/225)) ([6e0d934](https://github.com/thaynes43/dev-env/commit/6e0d93480eca5059fcb463b8f329418f5f3a8b66))
* **apiserver:** coordination fences, GitHub case, directory Unknown and object caps ([#223](https://github.com/thaynes43/dev-env/issues/223)) ([6644d8f](https://github.com/thaynes43/dev-env/commit/6644d8f8cb9b6f6dd757d8cc3928eff61dfad8ef))
* **canary-result:** keep retained canary results readable; once-only client fences ([#219](https://github.com/thaynes43/dev-env/issues/219)) ([3753b13](https://github.com/thaynes43/dev-env/commit/3753b1396a161253e35b76c04ef917262daae4b9))
* refuse canary prompts that repeat bound rules; widen the guard scan ([#229](https://github.com/thaynes43/dev-env/issues/229)) ([31fb105](https://github.com/thaynes43/dev-env/commit/31fb10593e28d139b01e627184f40ab405bab921))
* **taskbudget:** confirm accepted ledger writes, bound history, tolerate skew, close unlaunched children ([#221](https://github.com/thaynes43/dev-env/issues/221)) ([0a63581](https://github.com/thaynes43/dev-env/commit/0a6358133de1bcdb93b245783d0392be8d3d284b))
* truthful canary task result, resumable known non-attempt, capture gap freeze ([#222](https://github.com/thaynes43/dev-env/issues/222)) ([538c4f6](https://github.com/thaynes43/dev-env/commit/538c4f6e771a4fdeeb09586b560a5d2f4efe647c))

## [2.24.0](https://github.com/thaynes43/dev-env/compare/v2.23.0...v2.24.0) (2026-10-12)


### Features

* **controller:** prove original private worker ownership without admission ([#213](https://github.com/thaynes43/dev-env/issues/213)) ([b3aa4d9](https://github.com/thaynes43/dev-env/commit/b3aa4d93aa72afdec72ddd97a2303eb5860c368a))

## [2.23.0](https://github.com/thaynes43/dev-env/compare/v2.22.0...v2.23.0) (2026-10-12)


### Features

* **agent-run:** add bounded named session reads ([#210](https://github.com/thaynes43/dev-env/issues/210)) ([4c1e0c3](https://github.com/thaynes43/dev-env/commit/4c1e0c37cb228d54556237276b09b502914c027b))

## [2.22.0](https://github.com/thaynes43/dev-env/compare/v2.21.0...v2.22.0) (2026-10-12)


### Features

* **canary:** read retained probe results for initiating clients ([#208](https://github.com/thaynes43/dev-env/issues/208)) ([cd966d1](https://github.com/thaynes43/dev-env/commit/cd966d17c8d1a2bca82c27cc01be4d9a11ae5256))

## [2.21.0](https://github.com/thaynes43/dev-env/compare/v2.20.0...v2.21.0) (2026-10-11)


### Features

* **cli:** add single-request ID-only canary creation ([#206](https://github.com/thaynes43/dev-env/issues/206)) ([562d7df](https://github.com/thaynes43/dev-env/commit/562d7df2a059eb268a879edbb7c32fdda4065d47))
* **cli:** add single-request session directory reads ([#204](https://github.com/thaynes43/dev-env/issues/204)) ([c9493db](https://github.com/thaynes43/dev-env/commit/c9493db0ab9f5b899e78e5617b650f0bd7077d9e))

## [2.20.0](https://github.com/thaynes43/dev-env/compare/v2.19.0...v2.20.0) (2026-10-11)


### Features

* retain bounded private session directory metadata ([#199](https://github.com/thaynes43/dev-env/issues/199)) ([7fa1705](https://github.com/thaynes43/dev-env/commit/7fa1705e4981632f15580996c303848930913dbd))
* retain truthful initial invocation usage provenance ([#200](https://github.com/thaynes43/dev-env/issues/200)) ([a0ba2ee](https://github.com/thaynes43/dev-env/commit/a0ba2ee413d38e8368e99f6bb95809d85b214aff))


### Bug Fixes

* **controller:** retain protected private executor pods ([#202](https://github.com/thaynes43/dev-env/issues/202)) ([a44b5b1](https://github.com/thaynes43/dev-env/commit/a44b5b1e0b92b4c1a146254e03202617a58b7a01))

## [2.19.0](https://github.com/thaynes43/dev-env/compare/v2.18.0...v2.19.0) (2026-10-11)


### Features

* **agentd:** retain bounded partial managed output context ([#198](https://github.com/thaynes43/dev-env/issues/198)) ([24960dc](https://github.com/thaynes43/dev-env/commit/24960dc128b219c48f4a32ba9f25e778f20e9a66))
* **agentd:** retain common rules and private canary instruction inputs ([#195](https://github.com/thaynes43/dev-env/issues/195)) ([f1bb6ca](https://github.com/thaynes43/dev-env/commit/f1bb6ca26937557f6c823fc74b0ba385661f360a))

## [2.18.0](https://github.com/thaynes43/dev-env/compare/v2.17.0...v2.18.0) (2026-10-11)


### Features

* **coordination:** retain durable offline inbox and read acknowledgements ([#194](https://github.com/thaynes43/dev-env/issues/194)) ([f02d0ad](https://github.com/thaynes43/dev-env/commit/f02d0ad276d007105795dd8611d0725c5176869b))
* **operator:** admit one-attempt private managed rule canaries ([#191](https://github.com/thaynes43/dev-env/issues/191)) ([c062e98](https://github.com/thaynes43/dev-env/commit/c062e9897d95aa5da7643250a5b9811c4ecc8cae))

## [2.17.0](https://github.com/thaynes43/dev-env/compare/v2.16.0...v2.17.0) (2026-10-11)


### Features

* **coordination:** publish immutable context with scoped stopped reads ([#190](https://github.com/thaynes43/dev-env/issues/190)) ([5cfcf0e](https://github.com/thaynes43/dev-env/commit/5cfcf0e02f9d16d11b3a9d92bd9f56fde748d3d2))

## [2.16.0](https://github.com/thaynes43/dev-env/compare/v2.15.1...v2.16.0) (2026-10-11)


### Features

* **agentd:** guard private native Codex host preparation ([#185](https://github.com/thaynes43/dev-env/issues/185)) ([284e697](https://github.com/thaynes43/dev-env/commit/284e69762c48edc1370b12273d91ebbc758e436f))
* **coordination:** retain atomic explicit task ownership ([#187](https://github.com/thaynes43/dev-env/issues/187)) ([d95e8fb](https://github.com/thaynes43/dev-env/commit/d95e8fbe7b3e1c07eed75959819cd35f90a155c4))

## [2.15.1](https://github.com/thaynes43/dev-env/compare/v2.15.0...v2.15.1) (2026-10-11)


### Bug Fixes

* **agentd:** preserve owned wrapper modes under private umask ([#186](https://github.com/thaynes43/dev-env/issues/186)) ([9c5cd87](https://github.com/thaynes43/dev-env/commit/9c5cd87fadacee98fd79edc97c6a74def76b198b))

## [2.15.0](https://github.com/thaynes43/dev-env/compare/v2.14.0...v2.15.0) (2026-10-11)


### Features

* **controller:** retain private provider homes and session identity ([#183](https://github.com/thaynes43/dev-env/issues/183)) ([af80cfc](https://github.com/thaynes43/dev-env/commit/af80cfc8bc2bcb4cb28290ac110eff924308be76))

## [2.14.0](https://github.com/thaynes43/dev-env/compare/v2.13.0...v2.14.0) (2026-10-11)


### Features

* **agentd:** prepare owned private project roots and pinned anchors ([#181](https://github.com/thaynes43/dev-env/issues/181)) ([e34ad2c](https://github.com/thaynes43/dev-env/commit/e34ad2c07ab2c93b77e14f882adb058251ff8f90))

## [2.13.0](https://github.com/thaynes43/dev-env/compare/v2.12.0...v2.13.0) (2026-10-11)


### Features

* **agentd:** bootstrap trusted private project catalogs ([#179](https://github.com/thaynes43/dev-env/issues/179)) ([951eeaf](https://github.com/thaynes43/dev-env/commit/951eeafa43871825e6eb00ac2240fa31970b86ee))

## [2.12.0](https://github.com/thaynes43/dev-env/compare/v2.11.0...v2.12.0) (2026-10-10)


### Features

* prepare declared projects in private task worktrees ([#178](https://github.com/thaynes43/dev-env/issues/178)) ([7a634e5](https://github.com/thaynes43/dev-env/commit/7a634e5ec7ff8ffa91e504a83defe258dacca85c))


### Bug Fixes

* **taskbudget:** pin fixture Codex state to its private home ([#170](https://github.com/thaynes43/dev-env/issues/170)) ([3e16e2f](https://github.com/thaynes43/dev-env/commit/3e16e2ff96744d0b3ae3ce366b3a0f7bffb84cab))

## [2.11.0](https://github.com/thaynes43/dev-env/compare/v2.10.0...v2.11.0) (2026-10-10)


### Features

* **agentd:** add disabled owned foreground Codex executor ([#162](https://github.com/thaynes43/dev-env/issues/162)) ([a196280](https://github.com/thaynes43/dev-env/commit/a196280dba966ffa9ec84828bd775a7578c2ce31))
* **agentd:** wire owned host HTTPS gate and authenticated readiness ([#166](https://github.com/thaynes43/dev-env/issues/166)) ([d47bd0d](https://github.com/thaynes43/dev-env/commit/d47bd0d0d1e0be010ddf564a6f399c5c12c0145b))
* enforce finite budgets for managed executors ([#167](https://github.com/thaynes43/dev-env/issues/167)) ([079c0a2](https://github.com/thaynes43/dev-env/commit/079c0a227431b8ed7d15ea75c311e1e21c84a4ae))
* **operator:** admit isolated native lifecycle fixture ([#168](https://github.com/thaynes43/dev-env/issues/168)) ([cc8ba3c](https://github.com/thaynes43/dev-env/commit/cc8ba3cdace348befced9a039ffd188086b7dca4))
* retain logical task budgets and gate assigned host work ([#163](https://github.com/thaynes43/dev-env/issues/163)) ([53d7dea](https://github.com/thaynes43/dev-env/commit/53d7dea7531e1640a90333562af3a80c605cbead))

## [2.10.0](https://github.com/thaynes43/dev-env/compare/v2.9.1...v2.10.0) (2026-10-10)


### Features

* add disabled shared project catalog core ([#145](https://github.com/thaynes43/dev-env/issues/145)) ([084b66a](https://github.com/thaynes43/dev-env/commit/084b66ac064e337e361713ae6dd7d73bd72290d4))
* add retained Codex host lifecycle and recovery status ([#157](https://github.com/thaynes43/dev-env/issues/157)) ([ed64941](https://github.com/thaynes43/dev-env/commit/ed64941d6d91c0e32727f9f2f50eb5ebc256f4e2))
* guard opt-in shared workspace ownership ([#135](https://github.com/thaynes43/dev-env/issues/135)) ([316c03c](https://github.com/thaynes43/dev-env/commit/316c03c08a4ef174aa60d53d86ca7f509eb3a566))
* prepare bounded Git wait observations ([#146](https://github.com/thaynes43/dev-env/issues/146)) ([a5ae4a0](https://github.com/thaynes43/dev-env/commit/a5ae4a09cf89c49c185b35e11d3284fe8c7e698d))
* record authoritative child answers and resume exact Codex threads ([#155](https://github.com/thaynes43/dev-env/issues/155)) ([43972bd](https://github.com/thaynes43/dev-env/commit/43972bd8a725aaa1918fb2e938ee6bf550e84999))
* rescue shared tasks after verified executor stop ([#140](https://github.com/thaynes43/dev-env/issues/140)) ([7b3ce4c](https://github.com/thaynes43/dev-env/commit/7b3ce4cd4fbf314fd8633764d914401961dabfab))


### Bug Fixes

* **deps:** update module golang.org/x/crypto to v0.58.0 ([#122](https://github.com/thaynes43/dev-env/issues/122)) ([41e2497](https://github.com/thaynes43/dev-env/commit/41e2497f70808604a6f881d2239eaf77c1dea63f))
* publish Git wait fixture from reviewed main inputs ([#151](https://github.com/thaynes43/dev-env/issues/151)) ([0e0931a](https://github.com/thaynes43/dev-env/commit/0e0931ad3e4a733f3a4064251b9b548c164abcab))
* **trials:** retain diagnostics on helper interruption ([#139](https://github.com/thaynes43/dev-env/issues/139)) ([a222a69](https://github.com/thaynes43/dev-env/commit/a222a69311940bc7efd3b8b1f58352e7ddc40cdc))

## [2.9.1](https://github.com/thaynes43/dev-env/compare/v2.9.0...v2.9.1) (2026-10-09)


### Bug Fixes

* **deps:** update module github.com/prometheus/client_golang to v1.25.0 ([#121](https://github.com/thaynes43/dev-env/issues/121)) ([4a55a5d](https://github.com/thaynes43/dev-env/commit/4a55a5dc4002519340655efa1e81b5fe467fd43f))
* require current source for new tasks and document dev-env workflows ([#124](https://github.com/thaynes43/dev-env/issues/124)) ([759f084](https://github.com/thaynes43/dev-env/commit/759f084f52099cda258b5cd9f1a0eebecce5d284))

## [2.9.0](https://github.com/thaynes43/dev-env/compare/v2.8.0...v2.9.0) (2026-10-08)


### Features

* add disabled keeper-owned Proxmox credential backend ([#111](https://github.com/thaynes43/dev-env/issues/111)) ([eeb15e3](https://github.com/thaynes43/dev-env/commit/eeb15e37ffdcc990f8ae780b7c73e7ce4b166e25))


### Bug Fixes

* omit agent credential mounts from rescue holds ([#108](https://github.com/thaynes43/dev-env/issues/108)) ([d4c48bc](https://github.com/thaynes43/dev-env/commit/d4c48bca5cbc0f0f114d14bf9a8b3194c67f09f3))

## [2.8.0](https://github.com/thaynes43/dev-env/compare/v2.7.1...v2.8.0) (2026-10-08)


### Features

* **cli:** connect from laptop kubeconfig through verified TLS ([#103](https://github.com/thaynes43/dev-env/issues/103)) ([12a97c4](https://github.com/thaynes43/dev-env/commit/12a97c402917d2fbd01ff78f114498411fb63a5d))

## [2.7.1](https://github.com/thaynes43/dev-env/compare/v2.7.0...v2.7.1) (2026-10-08)


### Bug Fixes

* **deps:** update module github.com/prometheus/client_golang to v1.24.1 ([#99](https://github.com/thaynes43/dev-env/issues/99)) ([7e3b3ef](https://github.com/thaynes43/dev-env/commit/7e3b3ef66812de044a0d8dbeaaac40e62abc0a90))

## [2.7.0](https://github.com/thaynes43/dev-env/compare/v2.6.0...v2.7.0) (2026-10-08)


### Features

* rescues on a shelf pod: list, restore and pruning (D-67) ([#92](https://github.com/thaynes43/dev-env/issues/92)) ([035dfaa](https://github.com/thaynes43/dev-env/commit/035dfaa3b34777a04f2d643863bd7b0845ab132c))

## [2.6.0](https://github.com/thaynes43/dev-env/compare/v2.5.0...v2.6.0) (2026-10-07)


### Features

* **api,agentd,agent-run:** messages and logs (D-65) ([#85](https://github.com/thaynes43/dev-env/issues/85)) ([953f786](https://github.com/thaynes43/dev-env/commit/953f78686f81880c447b580853b7122b1e2eb45f))
* **api,operator,agent-run:** declare-activity on the API (D-66) ([#87](https://github.com/thaynes43/dev-env/issues/87)) ([44fff0f](https://github.com/thaynes43/dev-env/commit/44fff0feb2750794ad2f37db401f0318eea7b83d))

## [2.5.0](https://github.com/thaynes43/dev-env/compare/v2.4.0...v2.5.0) (2026-10-07)


### Features

* **api,agent-run:** a session's own timers at create (D-60) ([#82](https://github.com/thaynes43/dev-env/issues/82)) ([1d6cc53](https://github.com/thaynes43/dev-env/commit/1d6cc5395f82b9ef44a1a090c201d174cbeedd0e))
* **broker,agentd:** install kube grants in session tmpfs (D-63) ([0af613d](https://github.com/thaynes43/dev-env/commit/0af613d0660ba6a338905736bd47bd7c5c2a0504))
* **broker,operator:** egress grants and expiry backstop (D-64) ([763fe77](https://github.com/thaynes43/dev-env/commit/763fe77880b066e6d79cc2460832f1a017712812))
* **broker:** the access broker mode, kube and break-glass grants (plan 07 step 3) ([#74](https://github.com/thaynes43/dev-env/issues/74)) ([2ed524f](https://github.com/thaynes43/dev-env/commit/2ed524fdacff0deb31540fface56e005c0a0fa23))
* **operator:** the archive timer of a suspended session (D-62) ([#78](https://github.com/thaynes43/dev-env/issues/78)) ([aaa9c93](https://github.com/thaynes43/dev-env/commit/aaa9c93bab8555cb7bfa6a8237377b01e6c8db57))

## [2.4.0](https://github.com/thaynes43/dev-env/compare/v2.3.0...v2.4.0) (2026-10-07)


### Features

* **agentd:** idle detection, Claude's status and the newest activity (D-59) ([#75](https://github.com/thaynes43/dev-env/issues/75)) ([ecb977d](https://github.com/thaynes43/dev-env/commit/ecb977dde43b526e34dd20ec82b7eedb0addbb5e))
* **operator,api,agent-run:** suspend, resume and the idle timer (D-60) ([#76](https://github.com/thaynes43/dev-env/issues/76)) ([3e103b4](https://github.com/thaynes43/dev-env/commit/3e103b46f26940ee6879b4a2598ff8e0f288fc83))

## [2.3.0](https://github.com/thaynes43/dev-env/compare/v2.2.0...v2.3.0) (2026-10-07)


### Features

* **agentd,api,agent-run:** local sessions, resume on boot, attach (D-58) ([#73](https://github.com/thaynes43/dev-env/issues/73)) ([dbf32dc](https://github.com/thaynes43/dev-env/commit/dbf32dc235ddbb453337c30f8c721a9b1b4cc535))
* **api:** /v1/grants, request, list, show and release (plan 07 step 2) ([#72](https://github.com/thaynes43/dev-env/issues/72)) ([06841c8](https://github.com/thaynes43/dev-env/commit/06841c83ac5a3bfcf22377cb3bf4c786e6007abc))
* **api:** AccessGrant and GrantPolicy CRDs (plan 07 step 1) ([#66](https://github.com/thaynes43/dev-env/issues/66)) ([e588f29](https://github.com/thaynes43/dev-env/commit/e588f294d1aae983c3ce7354f6f52bcd354db46c))
* **operator:** serve the RescueFailed metric for the page (D-57) ([#69](https://github.com/thaynes43/dev-env/issues/69)) ([6cd7adc](https://github.com/thaynes43/dev-env/commit/6cd7adcfae04297d33f91591825b6295f918103b))

## [2.2.0](https://github.com/thaynes43/dev-env/compare/v2.1.0...v2.2.0) (2026-10-07)


### Features

* **operator,agentd:** a hold pod rescues a volume that has no pod (D-55) ([#68](https://github.com/thaynes43/dev-env/issues/68)) ([ef6660b](https://github.com/thaynes43/dev-env/commit/ef6660b93771df4217d9e72409e73a400709f703))

## [2.1.0](https://github.com/thaynes43/dev-env/compare/v2.0.1...v2.1.0) (2026-10-07)


### Features

* **images:** carry upstream license texts and THIRD_PARTY.md ([#64](https://github.com/thaynes43/dev-env/issues/64)) ([fac4751](https://github.com/thaynes43/dev-env/commit/fac47516763718465558a1b8fd191f67a3f5ac6f))

## [2.0.1](https://github.com/thaynes43/dev-env/compare/v2.0.0...v2.0.1) (2026-10-07)


### Bug Fixes

* **deps:** update k8s.io/utils digest to cf1189d ([#47](https://github.com/thaynes43/dev-env/issues/47)) ([51bfdbf](https://github.com/thaynes43/dev-env/commit/51bfdbfcc670510a3be15bc358dd43fbc0cd103b))
* **deps:** update module github.com/go-logr/logr to v1.4.4 ([#50](https://github.com/thaynes43/dev-env/issues/50)) ([7d74713](https://github.com/thaynes43/dev-env/commit/7d747131c188d1d87c80c0d07d72e2f54b95931c))
* **deps:** update sigs.k8s.io/json digest to 11ed52e ([#48](https://github.com/thaynes43/dev-env/issues/48)) ([195a5b3](https://github.com/thaynes43/dev-env/commit/195a5b334f867611c74fff846b9c663751f2b9d1))

## 2.0.0 (2026-10-07)


### Features

* **agent-run:** -p, list, show, reap and fleet against the /v1 API (plan 01 step 7) ([#34](https://github.com/thaynes43/dev-env/issues/34)) ([d25e453](https://github.com/thaynes43/dev-env/commit/d25e4537da2ac21b1dd53cdaa28df8b20be0ed37))
* **agentd:** clone, task in tmux, heartbeat, ctl status (plan 01 step 4, part 2) ([#27](https://github.com/thaynes43/dev-env/issues/27)) ([7a5446a](https://github.com/thaynes43/dev-env/commit/7a5446aaa8457a71208733d72d45afac4fcd7c91))
* **agentd:** config rendering, the port of dev-init.sh (plan 01 step 4, part 1) ([#25](https://github.com/thaynes43/dev-env/issues/25)) ([f424372](https://github.com/thaynes43/dev-env/commit/f42437264e28d4ce6185e88e2daeeec7623e13c2))
* **agentd:** ctl rescue (plan 01 step 4, part 3) ([#28](https://github.com/thaynes43/dev-env/issues/28)) ([02e8ab2](https://github.com/thaynes43/dev-env/commit/02e8ab2f46896f0faa34f69c68c53a3d2eb6e6f7))
* **agentd:** ctl rescue writes the bundle to the shared volume (plan 01 step 5, part 1) ([#32](https://github.com/thaynes43/dev-env/issues/32)) ([3c9b401](https://github.com/thaynes43/dev-env/commit/3c9b4016ab9e8447169436cbe8c044980bb4e76d))
* **api:** AgentSession schema rules and an envtest suite (plan 01 step 1) ([#24](https://github.com/thaynes43/dev-env/issues/24)) ([879e818](https://github.com/thaynes43/dev-env/commit/879e81830f226c76dd6ca11c2a8ccaa0630c1123))
* **api:** the /v1 API with TokenReview auth (plan 01 step 3) ([#31](https://github.com/thaynes43/dev-env/issues/31)) ([4112e6a](https://github.com/thaynes43/dev-env/commit/4112e6a67e6be1b12e0b82f125467905e6db0f3e))
* Go skeleton for dev-env v2 (KICKOFF B1) ([#14](https://github.com/thaynes43/dev-env/issues/14)) ([d9ace8e](https://github.com/thaynes43/dev-env/commit/d9ace8e53da2cd8d84258f398dc46d3a80e53120))
* **image:** the v2 agent image, built and smoke-tested in CI, published from a release tag (KICKOFF B5, D-53) ([#40](https://github.com/thaynes43/dev-env/issues/40)) ([4af8f81](https://github.com/thaynes43/dev-env/commit/4af8f81392e7fa29907c2d4373b2ce7cf1d848e9))
* **keeper:** mint the gh token every 40 minutes (plan 01 step 6) ([#39](https://github.com/thaynes43/dev-env/issues/39)) ([34e782e](https://github.com/thaynes43/dev-env/commit/34e782e8f6bfcc7899649688a7b67ad2690ad6b6))
* **operator:** deleting a session is a reap; one guarded pod delete (plan 01 step 2, part 2) ([#30](https://github.com/thaynes43/dev-env/issues/30)) ([7313a21](https://github.com/thaynes43/dev-env/commit/7313a210022f33d677500220e062e415e55859bc))
* **operator:** rescue before a suspend deletes the pod, archive after a verified rescue (plan 01 step 5, part 2) ([#36](https://github.com/thaynes43/dev-env/issues/36)) ([2149163](https://github.com/thaynes43/dev-env/commit/2149163456d029aa14ce1516e81dd8727a5f2aa3))
* **operator:** session pods and volumes from dev-env-templates (plan 01 step 2, part 1) ([#29](https://github.com/thaynes43/dev-env/issues/29)) ([9e3dc78](https://github.com/thaynes43/dev-env/commit/9e3dc78b3406d2a928bb9bfde4145b5668b1b9fe))
