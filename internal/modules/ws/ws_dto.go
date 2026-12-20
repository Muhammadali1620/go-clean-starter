package ws

// TicketResponse is a one-time WebSocket ticket: send it as ?ticket= on GET /api/v1/ws within
// expires_in seconds. It works once.
type TicketResponse struct {
	Ticket    string `json:"ticket" example:"Zk3qX0b8m2Yy7uVJcQe1rT9sLwN4pHaDfGiKoMxBvCs"`
	ExpiresIn int    `json:"expires_in" example:"30"`
}
