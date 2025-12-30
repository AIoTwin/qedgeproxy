# syntax=docker/dockerfile:1

##############################
# Stage 1: Build the binary  #
##############################
FROM golang:1.22-alpine AS builder

# Install necessary build tools
RUN apk add --no-cache git

WORKDIR /app

# Copy go.mod and go.sum, then download dependencies
COPY go.mod go.sum ./
RUN go mod download

# Copy source and build a fully static binary
COPY . ./
RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo -o /qedgeproxy

##############################
# Stage 2: Create the final image  #
##############################
FROM alpine:3.18

# (Optional) Install CA certificates if needed for HTTPS
RUN apk add --no-cache ca-certificates

WORKDIR /

# Copy the statically linked binary from the builder stage
COPY --from=builder /qedgeproxy .

# Set the environment variable to bypass the GC check
ENV ASSUME_NO_MOVING_GC_UNSAFE_RISK_IT_WITH=go1.22

EXPOSE 9090

ENTRYPOINT ["/qedgeproxy"]
