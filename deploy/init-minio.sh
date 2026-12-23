#!/bin/sh
set -eu
export MC_CONFIG_DIR=/tmp/mc
attempts=0
until mc alias set store http://minio:9000 "$MINIO_ROOT_USER" "$MINIO_ROOT_PASSWORD" >/dev/null 2>&1 &&
      mc admin info store >/dev/null 2>&1; do
  attempts=$((attempts + 1))
  if [ "$attempts" -ge 60 ]; then
    echo "MinIO unavailable or admin credentials rejected" >&2
    exit 1
  fi
  sleep 2
done

mc mb --ignore-existing store/cloud-storage
cat > /tmp/policy.json <<'EOF'
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["s3:GetBucketLocation", "s3:ListBucket", "s3:ListBucketMultipartUploads"],
      "Resource": ["arn:aws:s3:::cloud-storage"]
    },
    {
      "Effect": "Allow",
      "Action": ["s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:ListMultipartUploadParts", "s3:AbortMultipartUpload"],
      "Resource": ["arn:aws:s3:::cloud-storage/*"]
    }
  ]
}
EOF
mc admin policy create store gocloud /tmp/policy.json
if ! mc admin user info store "$MINIO_ACCESS_KEY_ID" >/dev/null 2>&1; then
  mc admin user add store "$MINIO_ACCESS_KEY_ID" "$MINIO_SECRET_ACCESS_KEY"
fi
if ! mc alias set client http://minio:9000 "$MINIO_ACCESS_KEY_ID" "$MINIO_SECRET_ACCESS_KEY" >/dev/null 2>&1 ||
   ! mc stat client/cloud-storage >/dev/null 2>&1; then
  mc admin policy attach store gocloud --user "$MINIO_ACCESS_KEY_ID"
  mc alias set client http://minio:9000 "$MINIO_ACCESS_KEY_ID" "$MINIO_SECRET_ACCESS_KEY"
fi
mc stat client/cloud-storage >/dev/null
