# malibu-node

Unified Malibu provider daemon (`github.com/MalibuAI/malibu-core/node`) with Linux NVIDIA `llama-server` backend support and Season 1 Genesis Nodes GPU telemetry.

## Quickstart (Linux NVIDIA + `llama-server`)

### 1. Start `llama-server`

Run `llama-server` bound to loopback with your GGUF model and desired slot concurrency:

```bash
llama-server \
  --model /path/to/model.gguf \
  --host 127.0.0.1 \
  --port 8080 \
  --ctx-size 32768 \
  --parallel 4 \
  --metrics
```

### 2. Build `malibu-node`

```bash
cd node
go build -o malibu-node ./cmd/malibu-node
```

### 3. Configure `node.yaml`

```yaml
coordinator_url: https://coordinator.malibu.tech
provider_id: my-nvidia-node
provider_token: "<your-provider-token>"
# invite_code: "<optional-genesis-invite-code>"

backend: llama-server
llama_server_url: http://127.0.0.1:8080
model_id: qwen2.5-32b-instruct-q4
max_context_tokens: 32768
max_concurrency: 4

gpu_telemetry:
  enabled: true
  nvidia_smi_path: nvidia-smi
```

Any field can also be overridden via `MALIBU_*` environment variables (`MALIBU_COORDINATOR_URL`, `MALIBU_PROVIDER_ID`, `MALIBU_PROVIDER_TOKEN`, `MALIBU_INVITE_CODE`, `MALIBU_BACKEND`, `MALIBU_LLAMA_SERVER_URL`, `MALIBU_MODEL_ID`, `MALIBU_MAX_CONTEXT_TOKENS`, `MALIBU_MAX_CONCURRENCY`, `MALIBU_GPU_TELEMETRY_ENABLED`, `MALIBU_NVIDIA_SMI_PATH`).

### 4. Verify with `doctor`

```bash
./malibu-node --config node.yaml doctor
```

`doctor` verifies:
- `llama-server` readiness (`GET /health`), served models (`GET /v1/models`), and slot/context limits (`GET /props`)
- Local NVIDIA GPU detection via `nvidia-smi --query-gpu=name,memory.total,driver_version,uuid --format=csv,noheader,nounits`
- Season 1 Genesis Nodes eligibility (`hardware_vendor: "nvidia"`, >= 16 GB VRAM)

Pass `--json` for machine-readable output.

### 5. Run the daemon

```bash
./malibu-node --config node.yaml serve
```

`malibu-node` connects to `wss://<coordinator>/ws/provider`, completes the provider handshake with Season 1 Genesis NVIDIA telemetry, sends periodic heartbeats, streams OpenAI-compatible SSE chat completions from `llama-server` with prompt/completion/cached token accounting and cancellation propagation, and automatically reconnects with exponential backoff.

## Development & Tests

```bash
cd node
go vet ./...
go test -race ./...
```
