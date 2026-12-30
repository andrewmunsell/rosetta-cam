# Rosetta Cam

Rosetta Cam is an open-source ONVIF bridge for battery-powered cameras. Your network video recorder (NVR) stays connected even when the cameras go to sleep.

[Getting started](#getting-started) · [Supported devices](docs/support-matrix.md) · [Configuration](docs/configuration.md) · [Developer guide](docs/development.md)

## Features

- Send motion alerts and live video to your recorder when a camera detects activity.
- Run multiple cameras in a single Docker container.
- Provide high- and low-resolution streams from the same camera.
- Optionally share live video from the Eufy app with your recorder.
- Test your setup with a built-in camera simulator.

## Getting started

Use Docker to [connect a Eufy camera](docs/eufy.md#pair-in-docker) or [try a simulated camera](docs/protect.md#start-one-container). Rosetta Cam gives each camera an ONVIF address you can add to your recorder.

For unattended installations, see the [Docker Compose and Kubernetes guide](docs/account-files.md).

## Compatibility

| Component | Current support |
| --- | --- |
| Cameras | [Eufy and the built-in simulator](docs/support-matrix.md#camera-platforms) |
| Recorders | Tested with [UniFi Protect](docs/support-matrix.md#recorder-compatibility) |
| Platforms | Linux on AMD64 and ARM64, with optional Intel graphics acceleration on AMD64 |

Opening live view in your recorder doesn’t wake a sleeping camera. See the [support matrix](docs/support-matrix.md) for details on each pairing.

## License

[MIT](LICENSE)
