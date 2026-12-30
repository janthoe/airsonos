# Changelog

## [0.1.5](https://github.com/janthoe/airsonos/compare/v0.1.4...v0.1.5) (2026-12-30)


### Bug Fixes

* prevent random playback stops and choppy audio in AirPlay 2 streaming ([838f1f0](https://github.com/janthoe/airsonos/commit/838f1f0b26a375f2faa4023882a339a48349a3a7))

## [0.1.4](https://github.com/janthoe/airsonos/compare/v0.1.3...v0.1.4) (2026-12-27)


### Documentation

* add motivation section to README ([702b986](https://github.com/janthoe/airsonos/commit/702b9868e211ff07692c5ee607fb64a7b9be4dc7))

## [0.1.3](https://github.com/janthoe/airsonos/compare/v0.1.2...v0.1.3) (2026-12-27)


### Documentation

* add architecture, protocol specs, and streaming flow documentation ([24e414d](https://github.com/janthoe/airsonos/commit/24e414d31e3813fdff6d7841be0c2b9be8de51a0))


### Continuous Integration

* add monthly auto-release workflow for pending and dependency updates ([6801c82](https://github.com/janthoe/airsonos/commit/6801c82746959b19906f5b2c6863db0130154d34))
* publish Linux and macOS arm64 binaries on release ([a8b5f18](https://github.com/janthoe/airsonos/commit/a8b5f18af898022aa01d7545fb02e1e8fe0e2814))


### Miscellaneous Chores

* add MIT license and document as-is maintenance policy ([41995e4](https://github.com/janthoe/airsonos/commit/41995e4afb761d9f0bf9f70938c6cbeec0d92830))
* **deps:** bump github.com/prometheus/common from 0.72.0 to 0.74.0 ([#6](https://github.com/janthoe/airsonos/issues/6)) ([9e1757c](https://github.com/janthoe/airsonos/commit/9e1757c62b9393b1c9c5ec0ad60f8102f0622253))

## [0.1.2](https://github.com/janthoe/airsonos/compare/v0.1.1...v0.1.2) (2026-12-27)


### Features

* add configurable AirPlay 2 picker icon (speaker, homepod, airplay) ([83810b1](https://github.com/janthoe/airsonos/commit/83810b15b26c28ecfbb1c1f3f4cad93a85250a19))
* add Prometheus telemetry, built-in healthcheck, and Linux Docker docs ([cb41fde](https://github.com/janthoe/airsonos/commit/cb41fde6ec0942263098de1a15e05c2d350380e7))

## [0.1.1](https://github.com/janthoe/airsonos/compare/v0.1.0...v0.1.1) (2026-12-27)


### Features

* initial AirSonos implementation ([b62b71c](https://github.com/janthoe/airsonos/commit/b62b71c98f5c7b6e8658d99aa20442b117d97626))


### Bug Fixes

* Close/drop ffmpeg stream on process kill ([feb0543](https://github.com/janthoe/airsonos/commit/feb0543d2b15ad1e74f15b44e015bc905584cee0))
