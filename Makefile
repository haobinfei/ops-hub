.PHONY: run test vet web web-build compose-up compose-down

run:
	go run ./cmd/authd

test:
	go test ./...

vet:
	go vet ./...

web:
	cd web && npm run dev

web-build:
	cd web && npm run build

compose-up:
	docker compose up -d --build

compose-down:
	docker compose down
