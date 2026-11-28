"""Shared Alibaba OSS client for release publishers. Credentials stay in the environment."""
import os

import oss2


def release_bucket():
    auth = oss2.Auth(os.environ["STARHUB_OSS_ACCESS_KEY_ID"], os.environ["STARHUB_OSS_ACCESS_KEY_SECRET"])
    endpoint = os.environ["STARHUB_OSS_ENDPOINT"].split("://")[-1]
    return oss2.Bucket(auth, "https://" + endpoint, os.environ["STARHUB_OSS_PUBLIC_BUCKET"])


def upload(bucket, path, key, content_type, immutable=False):
    headers = {"Content-Type": content_type}
    if immutable:
        headers["x-oss-forbid-overwrite"] = "true"
    return bucket.put_object_from_file(key, str(path), headers=headers)


if __name__ == "__main__":
    import sys
    upload(release_bucket(), *sys.argv[1:])
