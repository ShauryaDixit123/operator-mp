.PHONY: db backend frontend job build

db:          ## start Postgres (localhost:5440)
	docker compose up -d

backend:     ## run the Gin API on :8080
	cd backend && go run .

frontend:    ## run the React dev server on :5173 (proxies /api to :8080)
	cd frontend && npm run dev

job:         ## run one sync page; pass ARGS="-runs 10 -limit 5000 -year 2019"
	cd backend && go run . -job $(ARGS)

build:
	cd backend && go build -o bin/trip-insights .
	cd frontend && npm run build
