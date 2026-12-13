package config

import "os"

type Config struct {
	DatabaseURL     string
	Port            string
	CORSOrigin      string
	SocrataURL      string
	SocrataAppToken string
	WeatherURL      string
}

func Load() Config {
	return Config{
		DatabaseURL:     env("DATABASE_URL", "postgres://insights:insights@localhost:5440/insights?sslmode=disable"),
		Port:            env("PORT", "8080"),
		CORSOrigin:      env("CORS_ORIGIN", "http://localhost:5173"),
		SocrataURL:      env("SOCRATA_URL", "https://data.cityofchicago.org/resource/m6dm-c72p.json"),
		SocrataAppToken: os.Getenv("SOCRATA_APP_TOKEN"),
		WeatherURL:      env("WEATHER_URL", "https://api.open-meteo.com/v1/forecast"),
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
