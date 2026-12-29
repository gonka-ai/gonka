# MLNode

IMPORTNAT NOTE: Repo is originally named pow. Right after cloning, rename directory to mlnode.

## Setup

1. Set up .env in root, packages/api, packages/pow with the following (path below is an example):
```
PROJECT_ROOT=/mnt/ramdisk/tamaz/mlnode
```

2. Build docker image from root

```
source .env
docker build $PROJECT_ROOT/ -t comb-test -f $PROJECT_ROOT/packages/api/Dockerfile
```

3. Run server and then tests

```
docker compose run server
```

```
docker compose run pow-api-test
```
