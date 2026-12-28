# Build stage
FROM golang:1.25.8-alpine AS builder
 
WORKDIR /app
 
# Copy go mod files
COPY go.mod go.sum ./
 
# Download dependencies
RUN go mod download
 
# Copy source code
COPY . .
 
# Build the application
RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo -o server .
 
# Final stage
FROM alpine:latest
 
# Install ca-certificates for HTTPS
RUN apk --no-cache add ca-certificates
 
WORKDIR /root/
 
# Copy binary from builder
COPY --from=builder /app/server .
 
# Expose port (Cloud Run uses PORT env var, defaults to 8080)
EXPOSE 8080
 
# Run the server
CMD ["./server"]
 