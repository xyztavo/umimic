package config

import (
	"log/slog"
	"os"
	"strings"

	"github.com/joho/godotenv"
)

func init() {
	err := godotenv.Load()
	if err != nil {
		slog.Warn(".env file unavailable; continuing with environment variables")
	}
}

func GetOpenRouterAPIKey() string {
	return os.Getenv("OPENROUTER_API_KEY")
}

func GetPort() string {
	return os.Getenv("PORT")
}

func GetAllowedOrigins() []string {
	origins := os.Getenv("ALLOWED_ORIGINS")
	// Remove aspas (caso estejam no .env)
	origins = strings.Trim(origins, `"'`)

	parts := strings.Split(origins, ",")

	return parts
}

func GetRedisURL() string {
	return os.Getenv("UPSTASH_REDIS_REST_URL")
}

func GetRedisToken() string {
	return os.Getenv("UPSTASH_REDIS_REST_TOKEN")
}

// PadRelayDisabled turns the QR phone joystick's WebSocket relay off, for a
// deployment that does not want to carry it.
func PadRelayDisabled() bool {
	v := strings.Trim(strings.TrimSpace(os.Getenv("PAD_RELAY_DISABLED")), `"'`)
	return v == "1" || strings.EqualFold(v, "true")
}
