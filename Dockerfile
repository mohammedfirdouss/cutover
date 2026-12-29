FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /cutover .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /cutover /cutover
ENV CUTOVER_LOG=/tmp/cutover.db CUTOVER_ADDR=0.0.0.0 CUTOVER_BEHIND_PROXY=1
CMD ["/cutover", "serve"]
