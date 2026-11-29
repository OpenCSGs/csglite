import hashlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import oss2

import publish


class MemoryBucket:
    def __init__(self):
        self.objects = {}
        self.writes = []

    def get_object(self, key):
        if key not in self.objects:
            raise oss2.exceptions.NoSuchKey(404, {}, b"", {})
        return io.BytesIO(self.objects[key])

    def put_object_from_file(self, key, path, headers):
        assert headers["x-oss-forbid-overwrite"] == "true"
        assert key not in self.objects
        self.writes.append(key)
        self.objects[key] = Path(path).read_bytes()

    def put_object(self, key, body, headers):
        self.writes.append(key)
        self.objects[key] = body.encode()


class PublishTest(unittest.TestCase):
    def test_retry_conflict_and_promotion(self):
        bucket = MemoryBucket()
        with tempfile.TemporaryDirectory() as root, patch.object(publish, "release_bucket", return_value=bucket):
            directory = Path(root) / "v1.0.1" / "out"
            directory.mkdir(parents=True)
            archive = directory / "maya.tar.gz"
            archive.write_bytes(b"tested release")
            manifest = {"tag": "v1.0.1", "sm": ["8.0", "8.6"], "file": archive.name, "size": archive.stat().st_size,
                        "sha256": hashlib.sha256(archive.read_bytes()).hexdigest()}
            (directory / "manifest.json").write_text(json.dumps(manifest))
            prefix = "maya-releases/v1.0.1/"
            latest = "maya-releases/latest"
            with self.assertRaisesRegex(ValueError, "GPU target mismatch"):
                publish.publish(directory, manifest["tag"], "sm120")
            # A previous upload was interrupted after writing the archive.
            bucket.objects[prefix + archive.name] = archive.read_bytes()
            publish.publish(directory, manifest["tag"], "ampere")
            self.assertEqual(bucket.writes, [prefix + "manifest.json", latest])
            publish.publish(directory, manifest["tag"], "ampere")
            self.assertEqual(len(bucket.writes), 2)
            bucket.objects[latest] = b"v1.0.2\n"
            publish.publish(directory, manifest["tag"], "ampere")
            self.assertEqual(bucket.objects[latest], b"v1.0.2\n")
            bucket.objects[prefix + archive.name] = b"different release"
            with self.assertRaisesRegex(ValueError, "immutable object"):
                publish.publish(directory, manifest["tag"], "ampere")
            self.assertEqual(len(bucket.writes), 2)

            # Both GPU packages can be published under the same upstream tag.
            manifest["sm"] = ["12.0"]
            (directory / "manifest.json").write_text(json.dumps(manifest))
            publish.publish(directory, manifest["tag"], "sm120")
            self.assertEqual(bucket.objects["maya-releases/sm120/latest"], b"v1.0.1\n")
            self.assertEqual(bucket.objects[latest], b"v1.0.2\n")
            self.assertEqual(bucket.objects["maya-releases/sm120/v1.0.1/" + archive.name], archive.read_bytes())


if __name__ == "__main__":
    unittest.main()
