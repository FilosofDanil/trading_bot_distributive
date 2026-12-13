module trader

go 1.24.3

require (
	control v0.0.0
	densitybounce v0.0.0
	engine v0.0.0
	fundingcarry v0.0.0
)

require (
	github.com/go-telegram-bot-api/telegram-bot-api/v5 v5.5.1 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/joho/godotenv v1.5.1 // indirect
)

replace (
	control => ../control
	densitybounce => ../density_bounce
	engine => ../engine
	fundingcarry => ../funding_carry
)
