FROM python:3.13-slim
RUN pip install --no-cache-dir 'ouroboros-ai[litellm]==0.65.7'
WORKDIR /app
COPY planner/server.py planner/investigation.py /app/
USER 65532:65532
ENV PYTHONDONTWRITEBYTECODE=1 LITELLM_LOCAL_MODEL_COST_MAP=True
ENTRYPOINT ["python", "/app/server.py"]
