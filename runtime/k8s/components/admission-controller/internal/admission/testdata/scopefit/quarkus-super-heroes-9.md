fix(deps): update 2 vulnerable npm packages in ui-super-heroes/src/main/webui (medium)

2 npm package(s) resolved by `ui-super-heroes/src/main/webui/package-lock.json` have published security advisories (highest severity medium). Update each to at least its fixed version.

This is a dependency update. It is produced by the deterministic `ai-sdlc-npm-lock-update` Tekton pipeline (scripts disabled, lockfile only), not by code generation: run it with `directory=ui-super-heroes/src/main/webui`, `mode=update` and the packages `yaml@1.10.3`, `yaml@2.8.3`.

## Context

| Package | Severity | Current | Fixed in | Scope | Advisories |
| --- | --- | --- | --- | --- | --- |
| `yaml` | medium | 1.10.2 | 1.10.3 | runtime, transitive | GHSA-48c2-rrv3-qjmp, CVE-2026-33532 |
| `yaml` | medium | 2.3.3 | 2.8.3 | runtime, transitive | GHSA-48c2-rrv3-qjmp, CVE-2026-33532 |

## Acceptance criteria

- `ui-super-heroes/src/main/webui/package-lock.json` no longer resolves any listed package to a vulnerable version; each listed installed version is replaced by its fixed version or later: `yaml` 1.10.2 → ≥ 1.10.3, `yaml` 2.3.3 → ≥ 2.8.3.
- Dependency ranges in `ui-super-heroes/src/main/webui/package.json` change only where a fixed version is outside the current range.

## References

- [Dependabot alert dependabot 50](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/50)
- [GHSA-48c2-rrv3-qjmp](https://github.com/advisories/GHSA-48c2-rrv3-qjmp)
- [Dependabot alert dependabot 49](https://github.com/os-santiago/quarkus-super-heroes/security/dependabot/49)

<!-- ai-sdlc-lock-update: {"pipeline":"ai-sdlc-npm-lock-update","directory":"ui-super-heroes/src/main/webui","mode":"update","packages":["yaml@1.10.3","yaml@2.8.3"]} -->
<!-- ai-sdlc-finding: 4d1fa1643a41263ba0e86b432aecb7953434b7cb62557313bef249ddd05196d8 -->
<!-- ai-sdlc-finding: cb07df8ca97c634ec0b84706458f7486b00001598a2fb2a86abefbfc3ce8837c -->
