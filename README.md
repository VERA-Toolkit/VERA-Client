# VERA-Client

User-facing client and local-host scaffold.

## Status

Local Go bootstrap only. No service, runtime, authorization, persistence or UI is implemented.
The public/private release boundary must be confirmed before pushing implementation or internal contracts.

## Requirements and checks

- Go 1.27.4; no external Go dependencies.
- Module: `github.com/VERA-Toolkit/VERA-Client` (repository path casing is intentional).
- From MSYS2 UCRT64 or another Bash-capable development shell:

```sh
bash scripts/check.sh
```

The checks use shared user Go caches and run with GOWORK=off and GOTOOLCHAIN=local.
Packages currently have no business tests; `[no test files]` is expected and is not feature acceptance.
The CI file is a local draft, not an executed remote check.

## Package placeholders

- Root library package only; executable/service design belongs to implementation work.

No extra framework, endpoint, domain model or cross-repository dependency is implied by this layout.

## License

Code: Apache-2.0 (see LICENSE). Original repository documentation: [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
