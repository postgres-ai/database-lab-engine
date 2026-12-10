# DBLab Engine API

## Directory contents

- `openapi-v5.yaml`: self-contained OpenAPI 3.1.0 specification of the DBLab 5 API under `/api/v5` (84 paths, 104 operations), including the response envelope, exit codes `0..4`, and the `/api/v5/capabilities` report. The engine serves it at `/api/openapi-v5.yaml`. `TestCatalog_MatchesOpenAPISpec` fails if the spec diverges from `internal/srv/v5/capabilities.go`.
- `swagger-spec/`: legacy OpenAPI 3.0 specification of the DBLab 4.x root routes (`/api/swagger-spec/dblab_openapi.yaml`). Kept for backward compatibility.
- `swagger-ui/`: embedded Scalar API Reference viewer (`@scalar/api-reference` standalone bundle, vendored locally for offline use). The engine serves it on port `:2345/` (or `:2346/api/` through the CE UI proxy). It defaults to `openapi-v5.yaml` and includes a switcher for the legacy 4.x spec.
- `postman/`: Postman collection and environment files used to test the API in CI/CD pipelines via `newman`.

## Embedded API viewer

DBLab 5 replaces Swagger UI 4.14.2 with a vendored Scalar API Reference viewer because Swagger UI 4.x cannot render OpenAPI 3.1.0 documents.

Features included out of the box:

- Full OpenAPI 3.1.0 rendering for all `/api/v5/*` routes and schemas, plus a header toggle for the legacy 4.x OpenAPI 3.0 spec.
- Interactive Try-It-Out requests against the running engine using the `Verification-Token` header.
- Keyboard search (`Cmd+K` / `Ctrl+K`), light and dark themes, and client code snippets (`curl`, `fetch`, Go, Python).
- Offline operation: `scalar-api-reference.min.js` is bundled inside the image and disables external font CDN loading (`withDefaultFonts: false`) so zero external requests are made.

To run the viewer container standalone:

```bash
cd engine
docker build -f Dockerfile.swagger-ui -t dblab-api-docs:local .
docker run --rm -p 8080:80 dblab-api-docs:local
```

## Public API documentation

The hosted interactive DBLab 5 API Reference lives on the PostgresAI documentation site:

- https://postgres.ai/docs/reference-guides/database-lab-engine-api-reference

## Postman, newman, and CI/CD tests

Generate the Postman collection from the OpenAPI spec with [Portman](https://github.com/apideck-libraries/portman):

1. Install and initialize `portman`.
2. Run:

   ```bash
   portman --cliOptionsFile engine/api/postman/portman-cli.json
   ```

3. Review object creation and deletion ordering in the generated collection.
4. Commit, push, and verify Newman CI tests pass.
