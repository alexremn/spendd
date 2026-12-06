FROM python:3.13-slim@sha256:e48f59cdba69a3cbd9ed2cf0f348d90d45a8d350d98134cf1070bc106ee9ed90
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 PIP_DISABLE_PIP_VERSION_CHECK=1 PIP_ROOT_USER_ACTION=ignore
RUN useradd --uid 10001 --create-home lab
WORKDIR /app
COPY invoice-summarizer/requirements.lock .
RUN pip install --no-cache-dir --no-deps --require-hashes -r requirements.lock && pip check
COPY common common
COPY invoice-summarizer/app.py .
USER lab
CMD ["python", "app.py"]
