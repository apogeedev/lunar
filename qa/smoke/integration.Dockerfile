# Disposable runner for `make integration`: a fresh user with no credential
# store. Building it needs the network; run it with --network none. Build from
# `git archive HEAD` (see README.md) so only committed files are copied.
FROM node:22-bookworm AS node

FROM golang:1.26.5-bookworm
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && apt-get update && apt-get install -y --no-install-recommends chromium iproute2 procps tini tmux \
 && npm install -g --no-audit --no-fund @anthropic-ai/claude-code@2.1.337 @openai/codex@0.174.0 @opencode/cli@2.5.1 \
 && useradd --create-home runner
ENV CHROME_PATH=/usr/bin/chromium GOTOOLCHAIN=local
USER runner
WORKDIR /home/runner/lunar
COPY --chown=runner . .
# The version go.mod names.
RUN go install github.com/apogeedev/bdd/cmd/bdd@$(go list -m -f '{{.Version}}' github.com/apogeedev/bdd)
RUN go mod download && cd qa/smoke && npm install --no-audit --no-fund
# A reaping init: the tests kill process groups and expect the orphans to be gone.
ENTRYPOINT ["tini", "--"]
CMD ["make", "integration"]
