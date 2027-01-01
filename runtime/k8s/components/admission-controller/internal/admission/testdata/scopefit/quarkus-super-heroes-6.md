fix(deps): update 16 vulnerable npm packages in ui-super-heroes/src/main/webui (high)

16 npm package(s) resolved by `ui-super-heroes/src/main/webui/package-lock.json` have published security advisories (highest severity high). Update each to at least its fixed version.

This is a dependency update. It is produced by the deterministic `ai-sdlc-npm-lock-update` Tekton pipeline (scripts disabled, lockfile only), not by code generation: run it with `directory=ui-super-heroes/src/main/webui`, `mode=update` and the packages `webpack-dev-middleware@7.4.6`, `ws@7.5.11`, `ws@8.21.0`, `@babel/helpers@7.26.10`, `@babel/runtime@7.26.10`, `ajv@6.14.0`, `ajv@8.18.0`, `colord@2.9.4`, `ejs@3.1.10`, `micromatch@4.0.8`, `postcss-selector-parser@6.1.5`, `qs@6.16.1`, `serialize-javascript@7.0.5`, `uuid@11.1.1`, `webpack@5.104.1`, `webpack-dev-server@5.2.6`.

## Context

| Package | Severity | Current | Fixed in | Scope | Advisories |
| --- | --- | --- | --- | --- | --- |
| `webpack-dev-middleware` | high | 5.3.3 | 7.4.6 | runtime, transitive | GHSA-g84c-rxfj-3j2c, GHSA-wr3j-pwj9-hqq6, CVE-2024-29180, CVE-2026-76844 |
| `ws` | high | 7.5.9 | 7.5.11 | runtime, transitive | GHSA-3h5v-q93c-6h6q, GHSA-96hv-2xvq-fx4p, CVE-2024-37890, CVE-2026-48779 |
| `ws` | high | 8.14.2 | 8.21.0 | runtime, transitive | GHSA-3h5v-q93c-6h6q, GHSA-58qx-3vcg-4xpx, GHSA-96hv-2xvq-fx4p, CVE-2024-37890, CVE-2026-45736, CVE-2026-48779 |
| `@babel/helpers` | medium | 7.23.2 | 7.26.10 | runtime, transitive | GHSA-968p-4wvh-cqc8, CVE-2025-27789 |
| `@babel/runtime` | medium | 7.23.2 | 7.26.10 | runtime, transitive | GHSA-968p-4wvh-cqc8, CVE-2025-27789 |
| `ajv` | medium | 6.12.6 | 6.14.0 | runtime, transitive | GHSA-2g4f-4pwh-qvx6, CVE-2025-69873 |
| `ajv` | medium | 8.12.0 | 8.18.0 | runtime, transitive | GHSA-2g4f-4pwh-qvx6, CVE-2025-69873 |
| `colord` | medium | 2.9.3 | 2.9.4 | runtime, transitive | GHSA-2wm5-q62r-hmrv, CVE-2026-85062 |
| `ejs` | medium | 3.1.9 | 3.1.10 | runtime, transitive | GHSA-ghr5-ch3p-vcr6, CVE-2024-33883 |
| `micromatch` | medium | 4.0.5 | 4.0.8 | runtime, transitive | GHSA-952p-6rrq-rcjv, CVE-2024-4067 |
| `postcss-selector-parser` | medium | 6.0.13 | 6.1.5 | runtime, transitive | GHSA-rj75-hqrm-r3gf, CVE-2026-104844 |
| `qs` | medium | 6.14.2 | 6.16.1 | runtime, transitive | GHSA-4mjr-xmp4-gh2g, GHSA-6pq8-jhm2-2vcw, GHSA-q8mj-m7cp-5q26, CVE-2026-110816, CVE-2026-82417, CVE-2026-82562 |
| `serialize-javascript` | medium | 6.0.1 | 7.0.5 | runtime, transitive | GHSA-76p7-773f-r4q5, GHSA-qj8w-gfj5-8c6v, CVE-2024-11831, CVE-2026-34043 |
| `uuid` | medium | 8.3.2 | 11.1.1 | runtime, transitive | GHSA-w5hq-g745-h8pq, CVE-2026-41907 |
| `webpack` | medium | 5.89.0 | 5.104.1 | runtime, transitive | GHSA-38r7-794h-5758, GHSA-4vvj-4cpr-p986, GHSA-8fgc-7cc6-rx7x, CVE-2024-43788, CVE-2025-68157, CVE-2025-68458 |
| `webpack-dev-server` | medium | 4.15.1 | 5.2.6 | runtime, transitive | GHSA-4v9v-hfq4-rm2v, GHSA-79cf-xcqc-c78w, GHSA-9jgg-88mc-972h, CVE-2025-30359, CVE-2025-30360, CVE-2026-14620 |

## Acceptance criteria

- `ui-super-heroes/src/main/webui/package-lock.json` no longer resolves any listed package to a vulnerable version; each listed installed version is replaced by its fixed version or later: `webpack-dev-middleware` 5.3.3 → ≥ 7.4.6, `ws` 7.5.9 → ≥ 7.5.11, `ws` 8.14.2 → ≥ 8.21.0, `@babel/helpers` 7.23.2 → ≥ 7.26.10, `@babel/runtime` 7.23.2 → ≥ 7.26.10, `ajv` 6.12.6 → ≥ 6.14.0, `ajv` 8.12.0 → ≥ 8.18.0, `colord` 2.9.3 → ≥ 2.9.4, `ejs` 3.1.9 → ≥ 3.1.10, `micromatch` 4.0.5 → ≥ 4.0.8, `postcss-selector-parser` 6.0.13 → ≥ 6.1.5, `qs` 6.14.2 → ≥ 6.16.1, `serialize-javascript` 6.0.1 → ≥ 7.0.5, `uuid` 8.3.2 → ≥ 11.1.1, `webpack` 5.89.0 → ≥ 5.104.1, `webpack-dev-server` 4.15.1 → ≥ 5.2.6.
- Dependency ranges in `ui-super-heroes/src/main/webui/package.json` change only where a fixed version is outside the current range.

## References

- [Dependabot alert dependabot 111](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/111)
- [Dependabot alert dependabot 3](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/3)
- [GHSA-g84c-rxfj-3j2c](https://github.com/advisories/GHSA-g84c-rxfj-3j2c)
- [GHSA-wr3j-pwj9-hqq6](https://github.com/advisories/GHSA-wr3j-pwj9-hqq6)
- [Dependabot alert dependabot 6](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/6)
- [Dependabot alert dependabot 70](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/70)
- [GHSA-3h5v-q93c-6h6q](https://github.com/advisories/GHSA-3h5v-q93c-6h6q)
- [GHSA-96hv-2xvq-fx4p](https://github.com/advisories/GHSA-96hv-2xvq-fx4p)
- [Dependabot alert dependabot 63](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/63)
- [Dependabot alert dependabot 7](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/7)
- [Dependabot alert dependabot 71](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/71)
- [GHSA-58qx-3vcg-4xpx](https://github.com/advisories/GHSA-58qx-3vcg-4xpx)
- [Dependabot alert dependabot 15](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/15)
- [GHSA-968p-4wvh-cqc8](https://github.com/advisories/GHSA-968p-4wvh-cqc8)
- [Dependabot alert dependabot 16](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/16)
- [Dependabot alert dependabot 36](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/36)
- [GHSA-2g4f-4pwh-qvx6](https://github.com/advisories/GHSA-2g4f-4pwh-qvx6)
- [Dependabot alert dependabot 35](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/35)
- [Dependabot alert dependabot 106](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/106)
- [GHSA-2wm5-q62r-hmrv](https://github.com/advisories/GHSA-2wm5-q62r-hmrv)
- [Dependabot alert dependabot 4](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/4)
- [GHSA-ghr5-ch3p-vcr6](https://github.com/advisories/GHSA-ghr5-ch3p-vcr6)
- [Dependabot alert dependabot 8](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/8)
- [GHSA-952p-6rrq-rcjv](https://github.com/advisories/GHSA-952p-6rrq-rcjv)
- [Dependabot alert dependabot 129](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/129)
- [GHSA-rj75-hqrm-r3gf](https://github.com/advisories/GHSA-rj75-hqrm-r3gf)
- [Dependabot alert dependabot 104](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/104)
- [Dependabot alert dependabot 105](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/105)
- [Dependabot alert dependabot 130](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/130)
- [Dependabot alert dependabot 67](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/67)
- [GHSA-4mjr-xmp4-gh2g](https://github.com/advisories/GHSA-4mjr-xmp4-gh2g)
- [GHSA-6pq8-jhm2-2vcw](https://github.com/advisories/GHSA-6pq8-jhm2-2vcw)
- [GHSA-q8mj-m7cp-5q26](https://github.com/advisories/GHSA-q8mj-m7cp-5q26)
- [GHSA-x5fp-wj9c-mxmx](https://github.com/advisories/GHSA-x5fp-wj9c-mxmx)
- [Dependabot alert dependabot 14](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/14)
- [Dependabot alert dependabot 66](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/66)
- [GHSA-76p7-773f-r4q5](https://github.com/advisories/GHSA-76p7-773f-r4q5)
- [GHSA-qj8w-gfj5-8c6v](https://github.com/advisories/GHSA-qj8w-gfj5-8c6v)
- [Dependabot alert dependabot 65](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/65)
- [GHSA-w5hq-g745-h8pq](https://github.com/advisories/GHSA-w5hq-g745-h8pq)
- [Dependabot alert dependabot 32](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/32)
- [Dependabot alert dependabot 33](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/33)
- [Dependabot alert dependabot 9](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/9)
- [GHSA-38r7-794h-5758](https://github.com/advisories/GHSA-38r7-794h-5758)
- [GHSA-4vvj-4cpr-p986](https://github.com/advisories/GHSA-4vvj-4cpr-p986)
- [GHSA-8fgc-7cc6-rx7x](https://github.com/advisories/GHSA-8fgc-7cc6-rx7x)
- [Dependabot alert dependabot 19](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/19)
- [Dependabot alert dependabot 20](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/20)
- [Dependabot alert dependabot 62](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/62)
- [Dependabot alert dependabot 75](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/75)
- [Dependabot alert dependabot 86](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/86)
- [Dependabot alert dependabot 87](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/87)
- [GHSA-4v9v-hfq4-rm2v](https://github.com/advisories/GHSA-4v9v-hfq4-rm2v)
- [GHSA-79cf-xcqc-c78w](https://github.com/advisories/GHSA-79cf-xcqc-c78w)
- [GHSA-9jgg-88mc-972h](https://github.com/advisories/GHSA-9jgg-88mc-972h)
- [GHSA-f5vj-f2hx-8m93](https://github.com/advisories/GHSA-f5vj-f2hx-8m93)
- [GHSA-m28w-2pqf-7qgj](https://github.com/advisories/GHSA-m28w-2pqf-7qgj)
- [GHSA-mx8g-39q3-5c79](https://github.com/advisories/GHSA-mx8g-39q3-5c79)

<!-- ai-sdlc-lock-update: {"pipeline":"ai-sdlc-npm-lock-update","directory":"ui-super-heroes/src/main/webui","mode":"update","packages":["webpack-dev-middleware@7.4.6","ws@7.5.11","ws@8.21.0","@babel/helpers@7.26.10","@babel/runtime@7.26.10","ajv@6.14.0","ajv@8.18.0","colord@2.9.4","ejs@3.1.10","micromatch@4.0.8","postcss-selector-parser@6.1.5","qs@6.16.1","serialize-javascript@7.0.5","uuid@11.1.1","webpack@5.104.1","webpack-dev-server@5.2.6"]} -->
<!-- ai-sdlc-finding: a1e3f5511a97d86f336bda3cd4567673d3e3c15076be5f29aa4d4b67a323f428 -->
<!-- ai-sdlc-finding: cfc7a7130d2506d966124ba600e16653d020a96aca596644726cbe759891d4b1 -->
<!-- ai-sdlc-finding: 26fc6cd35d3ddac53b3ec3a3d9d322b0ba74457622a5549c02e48e2b402461aa -->
<!-- ai-sdlc-finding: 586e253b607e6c0dc250ff7e544dc7cc6be04a885b16d6a4e28636a0805a41c4 -->
<!-- ai-sdlc-finding: c2cc9723494fb930756fa91a4cfe7016210d1ac79ae02e169e543e5ab75212d8 -->
<!-- ai-sdlc-finding: 8852bef13529f30534b333abfb36e2029a1f3a5d6f4cb7341a43fb88c0a46e8f -->
<!-- ai-sdlc-finding: a42d8a01bd62925285a409a58522160c4c4a416616a2f49c0dd371392d22f371 -->
<!-- ai-sdlc-finding: 15cc741182b590920ac0a08e5be66892ca60278b14c23454385439227a02283a -->
<!-- ai-sdlc-finding: 43db1fd62dcc8837388cc2d991180dd4fa5520a30ca8af498ed0e6cd6bb4bd34 -->
<!-- ai-sdlc-finding: 6c0490cd4be68f3c248b0ab8db39fffe5527098cc50423abd04aacd57fe9cac5 -->
<!-- ai-sdlc-finding: 7c373b43a73f8ab99e7c7e0133bbe5845aa8d93a71a5b4bbe8017d5294be9a03 -->
<!-- ai-sdlc-finding: 85040c3bb1496e41ec9024abe5aa1f382858f8b30be58b59a92b851f1bc4b755 -->
<!-- ai-sdlc-finding: 36bbfcf651f14b7555cf421d2115a89e0d4715eb2543fb1f940a1e99870f9f1e -->
<!-- ai-sdlc-finding: 83d22a24c0d0ab6960d4aa6904e91224105802254104b9d603d31e9aa9fa7b1d -->
<!-- ai-sdlc-finding: 0047017280411020a1019e0d2124ef977eb5047ebec951a3af58e18a842d8798 -->
<!-- ai-sdlc-finding: 2f27fc825d9f1ecf217295d31bda40857c11219c496647cfa076f00c1c2dd535 -->
