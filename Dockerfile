# Sample image for gocker: a small Alpine image that prints a greeting.
FROM alpine:3.20

ARG GREETING="hello from gocker"
ENV APP_DIR=/app

WORKDIR $APP_DIR
RUN echo "$GREETING" > greeting.txt

LABEL org.opencontainers.image.title="gocker sample"

CMD ["cat", "/app/greeting.txt"]
