section: Verification

- A resource type of a type other than `registry-image` not being resolved natively: `atc/lidar` specs (real PostgreSQL, fake resolver) that a `type: git` type is not resolved, logs no error, creates no `registry-image` resource config and is checked by the check build of a resource using it, and that a `type: docker-image` type whose source has `repository` and `tag` is not resolved either. Not run anywhere.
