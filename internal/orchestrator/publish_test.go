// This file is part of arduino-app-cli.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package orchestrator

import (
	"testing"

	"github.com/arduino/go-paths-helper"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/arduino/arduino-app-cli/internal/orchestrator/app"
	"github.com/arduino/arduino-app-cli/internal/orchestrator/bricksindex"
	"github.com/arduino/arduino-app-cli/internal/orchestrator/modelsindex"
	"github.com/arduino/arduino-app-cli/internal/orchestrator/servicesindex"
	"github.com/arduino/arduino-app-cli/internal/platform"
)

func TestWritePublishedCompose(t *testing.T) {
	cfg := setTestOrchestratorConfig(t)
	appDir := paths.New(t.TempDir())
	require.NoError(t, appDir.Join("python").MkdirAll())
	require.NoError(t, appDir.Join("python", "main.py").WriteFile([]byte("")))
	require.NoError(t, appDir.Join("app.yaml").WriteFile([]byte("name: my-app\nbricks:\n- arduino:detector\n")))
	arduinoApp, err := app.Load(appDir)
	require.NoError(t, err)

	brickPath := cfg.AssetDir().Join("compose", "arduino", "detector")
	require.NoError(t, brickPath.MkdirAll())
	require.NoError(t, brickPath.Join("brick_compose.yaml").WriteFile([]byte(`
services:
  runner:
    image: arduino/runner:1
    command: sh -c "echo $$HOME"
    devices:
      - /dev/dma_heap/system
    volumes:
      - `+cfg.EIModelsDir().String()+`:/ei
      - /home/arduino/custom:/custom
      - ${MODELS_PATH}/edge-impulse:/models
      - ${APP_HOME}/assets:/assets
      - ${HOST_DSP_INSTALLATION_PATH:-/other}:/usr/share/qcom
      - cache:/cache
volumes:
  cache: {}
`)))
	require.NoError(t, cfg.AssetDir().Join("bricks-list.yaml").WriteFile([]byte("bricks:\n- id: arduino:detector\n  name: Detector\n")))
	require.NoError(t, cfg.AssetDir().Join("services").MkdirAll())
	servicesIndex, err := servicesindex.Load(platform.GetPlatform(nil), cfg.AssetDir().Join("services"))
	require.NoError(t, err)
	bricksIndex, err := bricksindex.Load(platform.GetPlatform(nil), cfg.AssetDir())
	require.NoError(t, err)

	stateDir := arduinoApp.ProvisioningStateDir()
	require.NoError(t, stateDir.Join(".venv").MkdirAll())
	require.NoError(t, stateDir.Join("models-list.yaml").WriteFile([]byte("models: []\n")))
	require.NoError(t, appDir.Join(app.ReleaseManifestFileName).WriteFile([]byte("schema: 1\nname: my-app\ntarget: unoq\n")))
	board, _ := platform.ForBoard(platform.BoardVentunoQ)
	require.NoError(t, generateComposeTemplate(&arduinoApp, stateDir, bricksIndex, servicesIndex, "python-apps-base:1",
		cfg, types.Mapping{"CUSTOM_MODEL_PATH": "/home/arduino/custom"}, board, false))

	require.NoError(t, writePublishedCompose(t.Context(), appDir, cfg))

	published, err := appDir.Join(publishedComposeFileName).ReadFile()
	require.NoError(t, err)
	// The whole file: anything of this board that slips in has to show up here.
	assert.YAMLEq(t, `
networks:
  default: {}
volumes:
  cache: {}
services:
  main:
    image: python-apps-base:1
    entrypoint: [/run.sh]
    user: "0:0"
    depends_on:
      runner: {condition: service_started, required: true}
    device_cgroup_rules:
    - c 226:* rmw
    - c 81:* rmw
    - c 116:* rmw
    - c 188:* rmw
    - c 166:* rmw
    environment: {CUSTOM_MODEL_PATH: /home/arduino/custom, HOST_DSP_INSTALLATION_PATH: /usr/share/qcom}
    extra_hosts: ["msgpack-rpc-router=host-gateway"]
    logging: {driver: json-file, options: {max-file: "2", max-size: 5m}}
    networks: {default: null}
    volumes:
    - {type: bind, source: ., target: /app}
    - {type: bind, source: /dev, target: /dev}
    - {type: bind, source: /run/udev, target: /run/udev, read_only: true, bind: {create_host_path: false}}
  runner:
    image: arduino/runner:1
    command: [sh, -c, "echo $$HOME"]
    user: "0:0"
    devices: ["/dev/dma_heap/system:/dev/dma_heap/system:rwm"]
    environment: {CUSTOM_MODEL_PATH: /home/arduino/custom, HOST_DSP_INSTALLATION_PATH: /usr/share/qcom}
    networks: {default: null}
    volumes:
    - {type: bind, source: ./assets, target: /assets, bind: {}}
    - {type: bind, source: /usr/share/qcom, target: /usr/share/qcom, bind: {}}
    - {type: volume, source: cache, target: /cache, volume: {}}
`, string(published))

	left, err := stateDir.ReadDir()
	require.NoError(t, err)
	require.Len(t, left, 1, "only the python environment ships")
	assert.Equal(t, ".venv", left[0].Base())
	assert.False(t, appDir.Join(app.ReleaseManifestFileName).Exist())
}

func TestCheckPublishable(t *testing.T) {
	assetDir := paths.New(t.TempDir())
	require.NoError(t, assetDir.Join("bricks-list.yaml").WriteFile([]byte(`
bricks:
- id: arduino:plain
  name: Plain
- id: arduino:secret
  name: Secret
  variables:
  - {name: API_KEY, secret: true}
- id: arduino:image_model
  name: Image model
  require_model: true
  model_name: in-image
- id: arduino:board_model
  name: Board model
  require_model: true
  model_name: downloaded
`)))
	require.NoError(t, assetDir.Join("models-list.yaml").WriteFile([]byte(`
models:
- in-image:
    name: In image
    deployment: {handler: h, pre-loaded: true}
- downloaded:
    name: Downloaded
    deployment: {handler: h}
`)))
	require.NoError(t, assetDir.Join("models-handlers.yaml").WriteFile([]byte(`
handlers:
- h:
    description: Handler
    image: downloader:1
    volumes: [/models]
    actions:
    - download: {command: [download]}
    - delete: {command: [delete]}
    - check: {command: [check]}
`)))
	board, _ := platform.ForBoard(platform.BoardVentunoQ)
	bricksIndex, err := bricksindex.Load(board, assetDir)
	require.NoError(t, err)
	cfg := setTestOrchestratorConfig(t)
	modelsIndex, err := modelsindex.Load(board, assetDir, cfg.ModelsDir(), cfg.CustomModelsDir(), nil, cfg)
	require.NoError(t, err)

	check := func(sketch bool, bricks ...string) error {
		appDir := paths.New(t.TempDir())
		if sketch {
			appDir = createTestAppWithSketch(t)
		}
		arduinoApp := app.ArduinoApp{Name: "a", FullPath: appDir}
		if sketch {
			arduinoApp, err = app.Load(appDir)
			require.NoError(t, err)
		}
		for _, id := range bricks {
			arduinoApp.Descriptor.Bricks = append(arduinoApp.Descriptor.Bricks, app.Brick{ID: id})
		}
		return checkPublishable(t.Context(), arduinoApp, bricksIndex, modelsIndex)
	}

	require.NoError(t, check(false, "arduino:plain", "arduino:image_model"))

	err = check(true, "arduino:secret", "arduino:board_model", "acme:third_party")
	require.ErrorIs(t, err, ErrBadRequest)
	for _, issue := range []string{"sketch", "API_KEY", "model downloaded", "acme:third_party"} {
		assert.ErrorContains(t, err, issue)
	}
}
