LF_URLS := http://localhost:8081,http://localhost:8082,http://localhost:8083,http://localhost:8084,http://localhost:8085
LL_URLS := http://localhost:8091,http://localhost:8092,http://localhost:8093,http://localhost:8094,http://localhost:8095
PY := .venv/bin/python

.PHONY: build test-unit up down test-integration matrix-local aws-up aws-run aws-down plots report venv

build:
	go build -o bin/kvnode ./cmd/kvnode
	go build -o bin/loadtest ./cmd/loadtest

test-unit:
	gofmt -l . && go vet ./... && go test ./...

up:
	docker build -t hw10-kvnode:latest .
	docker compose -p hw10lf -f deploy/docker-compose.leaderfollower.yml up -d --no-build
	docker compose -p hw10ll -f deploy/docker-compose.leaderless.yml up -d --no-build

down:
	docker compose -p hw10lf -f deploy/docker-compose.leaderfollower.yml down
	docker compose -p hw10ll -f deploy/docker-compose.leaderless.yml down

test-integration:
	LF_URLS=$(LF_URLS) LL_URLS=$(LL_URLS) go test -tags integration -count=1 -v ./tests/integration | tee results/local/tests.txt

matrix-local: build
	scripts/run_matrix.sh lf results/local 10s 0s $(LF_URLS) & \
	scripts/run_matrix.sh ll results/local 10s 0s $(LL_URLS) & wait

aws-up:
	scripts/aws_up.sh

aws-run:
	scripts/aws_run.sh 45s 5s

aws-down:
	scripts/aws_down.sh

venv:
	python3 -m venv .venv && .venv/bin/pip install matplotlib pandas numpy markdown pypdf

plots:
	$(PY) analysis/plot.py results/aws report/figures

report:
	$(PY) scripts/md2pdf.py report/report.md report/report.pdf
	$(PY) scripts/md2pdf.py docs/turboquant_scalability.md docs/turboquant_scalability.pdf
