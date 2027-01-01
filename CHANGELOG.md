# Changelog

## [1.6.0](https://github.com/bluesky-social/diderot/compare/v1.5.0...v1.6.0) (2027-01-01)


### Features

* **github:** add GitHub App authentication and sync/pagination hardening ([#77](https://github.com/bluesky-social/diderot/issues/77)) ([fbed1c5](https://github.com/bluesky-social/diderot/commit/fbed1c5a95019ae0a57b17f8934e4e77b5709860))

## [1.5.0](https://github.com/bluesky-social/diderot/compare/v1.4.0...v1.5.0) (2027-01-01)


### Features

* **metrics:** export hybrid retrieval/FTS backfill metrics and attribute child MCP tool names ([#74](https://github.com/bluesky-social/diderot/issues/74)) ([0cc30d2](https://github.com/bluesky-social/diderot/commit/0cc30d2622466351d3928fd0a1eadb8d4f967ab5))

## [1.4.0](https://github.com/bluesky-social/diderot/compare/v1.3.0...v1.4.0) (2027-01-01)


### Features

* add GitHub source for pull requests, issues, and discussions ([#72](https://github.com/bluesky-social/diderot/issues/72)) ([8b1aebe](https://github.com/bluesky-social/diderot/commit/8b1aebe75a5712f6a2dcc1e6e599822e9613d5e9))
* live MCP ask progress, pre-delivery URL verification, Notion exact refs, and history compaction ([#70](https://github.com/bluesky-social/diderot/issues/70)) ([c4f300e](https://github.com/bluesky-social/diderot/commit/c4f300eaf1f7fadcf93707f4d848b9d84b71849f))


### Performance Improvements

* **retrieve,ask:** eliminate regex/JSON/GC hot spots found via Microscope profiling ([#73](https://github.com/bluesky-social/diderot/issues/73)) ([834ca1c](https://github.com/bluesky-social/diderot/commit/834ca1c6657286c41746f4905cf37eb1504015e0))

## [1.3.0](https://github.com/bluesky-social/diderot/compare/v1.2.4...v1.3.0) (2027-01-01)


### Features

* hybrid dense+lexical RRF retrieval, structure-aware chunking, and retrieve channel filter ([#68](https://github.com/bluesky-social/diderot/issues/68)) ([6a6a564](https://github.com/bluesky-social/diderot/commit/6a6a5649ecf9a1da354ef80d9ac6489d1ad9fd8e))

## [1.2.4](https://github.com/bluesky-social/diderot/compare/v1.2.3...v1.2.4) (2026-12-31)


### Bug Fixes

* repair bugs, hot-path performance, and documentation accuracy ([#67](https://github.com/bluesky-social/diderot/issues/67)) ([f24d4a8](https://github.com/bluesky-social/diderot/commit/f24d4a8440091683103c34a080ee7f1b87549187))


### Performance Improvements

* **ci:** speed up testdb resets, migrations, replica tests, and CI caching ([#65](https://github.com/bluesky-social/diderot/issues/65)) ([3197e85](https://github.com/bluesky-social/diderot/commit/3197e85c1900e62335988270e9fbc40bb97f19a5))

## [1.2.3](https://github.com/bluesky-social/diderot/compare/v1.2.2...v1.2.3) (2026-12-29)


### Bug Fixes

* **deps:** update busybox:1.38.0 docker digest to 850f8d5 ([#56](https://github.com/bluesky-social/diderot/issues/56)) ([102e3c0](https://github.com/bluesky-social/diderot/commit/102e3c08ef09bf2bc86ed8206012238f433e14d3))
* **deps:** update docker.io/arigaio/atlas docker tag to v1.4.5 ([#57](https://github.com/bluesky-social/diderot/issues/57)) ([11e37c3](https://github.com/bluesky-social/diderot/commit/11e37c390506a8b5599dce467096881bdadd6c4f))
* **deps:** update module github.com/aws/smithy-go to v1.30.0 ([#51](https://github.com/bluesky-social/diderot/issues/51)) ([740be91](https://github.com/bluesky-social/diderot/commit/740be91164dbe34fc865a7cd021f17840f50bdbd))
* **deps:** update qdrant/qdrant docker tag to v1.21.0 ([#58](https://github.com/bluesky-social/diderot/issues/58)) ([1088e44](https://github.com/bluesky-social/diderot/commit/1088e44b400a802715c154521d15dc81010b2f16))

## [1.2.2](https://github.com/bluesky-social/diderot/compare/v1.2.1...v1.2.2) (2026-12-14)


### Bug Fixes

* **deps:** update docker.io/arigaio/atlas docker tag to v1.4.4 ([#31](https://github.com/bluesky-social/diderot/issues/31)) ([dfd96cc](https://github.com/bluesky-social/diderot/commit/dfd96cc9096c4ce9abc7911a1378a71b9dae1b96))
* **deps:** update go dependencies ([#30](https://github.com/bluesky-social/diderot/issues/30)) ([f8bc73d](https://github.com/bluesky-social/diderot/commit/f8bc73db081f409894db8e7d077bcbed14169a6c))
* **deps:** update Go to 1.27.5 and golang.org/x/net to v0.64.0 ([#48](https://github.com/bluesky-social/diderot/issues/48)) ([13d789d](https://github.com/bluesky-social/diderot/commit/13d789d5279a8b66d35b60be59d56f289596c17d))
* **deps:** update qdrant/qdrant docker tag to v1.20.3 ([#33](https://github.com/bluesky-social/diderot/issues/33)) ([f253ad2](https://github.com/bluesky-social/diderot/commit/f253ad21c6bb9cb6dbd530873c8a8f0e66f12a90))

## [1.2.1](https://github.com/bluesky-social/diderot/compare/v1.2.0...v1.2.1) (2026-12-02)


### Bug Fixes

* **deps:** pin modernc.org/libc to the version sqlite requires ([#27](https://github.com/bluesky-social/diderot/issues/27)) ([d2957bc](https://github.com/bluesky-social/diderot/commit/d2957bcd82f3b5a983be3ee31a3b88062ac6f6e0))
* **deps:** update docker.io/library/golang:1.27.4-bookworm docker digest to ce59b41 ([#14](https://github.com/bluesky-social/diderot/issues/14)) ([1f63e95](https://github.com/bluesky-social/diderot/commit/1f63e95288c17f5b933acc0a18452e4830e3ee76))
* **deps:** update go dependencies ([#25](https://github.com/bluesky-social/diderot/issues/25)) ([e80b5b3](https://github.com/bluesky-social/diderot/commit/e80b5b347b96712216fd5d8ecd704af05b1ef70d))

## [1.2.0](https://github.com/bluesky-social/diderot/compare/v1.1.0...v1.2.0) (2026-11-26)


### Features

* **sessions:** add Antigravity session decoder and shipping support ([#8](https://github.com/bluesky-social/diderot/issues/8)) ([c6223bc](https://github.com/bluesky-social/diderot/commit/c6223bc0746505615343f94f31abf05840195448))
* **sessions:** ship sessions from five more agent harnesses ([#9](https://github.com/bluesky-social/diderot/issues/9)) ([da42124](https://github.com/bluesky-social/diderot/commit/da4212437e3a79dd558aeaa71157cfaed6e36e8d))


### Bug Fixes

* **deps:** update adobe/s3mock docker tag to v5 ([#5](https://github.com/bluesky-social/diderot/issues/5)) ([45d0d67](https://github.com/bluesky-social/diderot/commit/45d0d671090198acff59a0bce610edd978772934))
* **deps:** update docker.io/arigaio/atlas docker tag to v1.4.1 ([#13](https://github.com/bluesky-social/diderot/issues/13)) ([096bd75](https://github.com/bluesky-social/diderot/commit/096bd754f5bbe40d0ea4be4c917f5646b69230a0))
* **deps:** update go dependencies ([#23](https://github.com/bluesky-social/diderot/issues/23)) ([87b4e8f](https://github.com/bluesky-social/diderot/commit/87b4e8fd358b2ebfeb90539ad6963c7564147bdd))
* **deps:** update go dependencies ([#3](https://github.com/bluesky-social/diderot/issues/3)) ([14f4e36](https://github.com/bluesky-social/diderot/commit/14f4e36ff3014c58ccff16ed6bf0b88137732eed))

## [1.1.0](https://github.com/bluesky-social/diderot/compare/v1.0.0...v1.1.0) (2026-11-23)


### Features

* **linear:** sign in as an OAuth application ([#12](https://github.com/bluesky-social/diderot/issues/12)) ([5b8c833](https://github.com/bluesky-social/diderot/commit/5b8c83315d6c130f8fd2b574b58fb7b354fdf3b2))


### Bug Fixes

* **deps:** update module github.com/standard-webhooks/standard-webhooks/libraries to v1 ([#10](https://github.com/bluesky-social/diderot/issues/10)) ([3b42f11](https://github.com/bluesky-social/diderot/commit/3b42f110828a099a0418b555da93d294ed8bae99))

## [1.0.0](https://github.com/bluesky-social/diderot/compare/v0.29.0...v1.0.0) (2026-11-20)


### Features

* first public release of Diderot ([98b09d8](https://github.com/bluesky-social/diderot/commit/98b09d8a25d55e1f91b4196d40ffaf1cc47051f4))

## [Earlier releases]

Diderot was developed in a private repository before this one, and the
history of its releases there is not public.
