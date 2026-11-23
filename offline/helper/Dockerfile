FROM python:3.12-slim
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg \
    && rm -rf /var/lib/apt/lists/* && pip install --no-cache-dir aiohttp==3.11.18 hassil==3.12.1 rapidfuzz==3.13.0 PyYAML==6.0.2 wyoming==1.7.2
WORKDIR /app
COPY app.py matcher.py ./
USER 1000
CMD ["python", "-u", "app.py"]
