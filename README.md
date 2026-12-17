# Rootsight

**AI-Powered Cloud Observability & Incident Intelligence**  
*Monitor. Detect. Investigate. Resolve.*

Rootsight is a self-hosted observability platform that pairs an authenticated, multi-tenant OpenTelemetry ingestion pipeline with automated incident deduplication and evidence-grounded local AI root-cause investigation.

---

## Architecture Overview

- **Edge / Reverse Proxy:** Nginx (`infrastructure/nginx/nginx.conf`)
- **Backend & Ingest Gateway (`backend/`):** Go REST API (`cmd/server`) + authenticating OTLP Ingest Gateway (`cmd/ingest`) that stamps `rootsight.project_id` server-side and enforces scoped reads
- **AI Service (`ai-service/`):** Python (FastAPI) for deterministic evidence collection, statistical anomaly detection, Ollama LLM orchestration, strict schema/citation validation, and fallback reporting
- **Frontend (`frontend/`):** React + TypeScript + Apache ECharts
- **Observability Stack (`infrastructure/`):** OpenTelemetry Collector, Prometheus (metrics), Loki (logs), Tempo (traces), Grafana OSS (dev/demo exploration only)
- **Relational & Cache Stores:** PostgreSQL (source of truth) and Redis (alert state, cooldown keys, AI job queue, SSE pub/sub)
- **Sample Target App (`sample-app/`):** 4 instrumented Go services (`api-gateway`, `order`, `payment`, `inventory`)

### Network Isolation Model
- `rootsight-edge`: Public-facing services (`nginx`, and later `frontend`, `backend`, `ingest`).
- `rootsight-internal` (`internal: true`): Databases, Redis, and telemetry storage (`postgres`, `redis`, and later `otel-collector`, `prometheus`, `loki`, `tempo`). Raw telemetry stores are never directly exposed to the browser.

---

## Repository Layout

```text
.
├── frontend/               # React + TypeScript UI (components, pages, hooks, services)
├── backend/                # Go backend
│   ├── cmd/server/         # Main REST API & alert evaluator
│   ├── cmd/ingest/         # Authenticating OTLP ingest gateway
│   ├── internal/           # auth, projects, services, telemetry, incidents, alerts, database
│   └── migrations/         # PostgreSQL schema migrations
├── ai-service/             # Python FastAPI service (anomaly detection, investigation, LLM, schemas)
├── sample-app/             # Instrumented Go e-commerce sample services
├── infrastructure/         # Configs for otel, prometheus, loki, tempo, grafana, nginx, docker
├── docs/                   # Architecture, API, database, setup docs & screenshots
├── scripts/                # Fault-injection triggers & k6 load tests
├── docker-compose.yml      # Local container orchestration
└── .env.example            # Template environment configuration
```

---

## Local Setup

### Prerequisites
- Docker Engine / Docker Desktop + Docker Compose
- Go, Python 3, and Node.js
- Ollama installed natively on the host (for AI investigation in later phases)

### Getting Started
1. Create your local environment file:
   ```bash
   cp .env.example .env
   ```
2. Validate the Compose configuration:
   ```bash
   docker compose config
   ```
3. Start the baseline infrastructure services:
   ```bash
   docker compose up -d
   ```
4. Verify the Nginx reverse proxy health check:
   ```bash
   curl http://localhost:8080/healthz
   ```
