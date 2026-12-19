FROM python:3.13-slim@sha256:e48f59cdba69a3cbd9ed2cf0f348d90d45a8d350d98134cf1070bc106ee9ed90
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
WORKDIR /app
COPY requirements.lock .
RUN pip install --no-cache-dir --require-hashes --root-user-action=ignore --disable-pip-version-check -r requirements.lock
COPY check_capture.py bill.py reconcile.py ./
COPY tests ./tests
CMD ["python", "check_capture.py"]
