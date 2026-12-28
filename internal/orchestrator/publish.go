// This file is part of arduino-app-cli.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package orchestrator

import (
	"archive/tar"
	"bytes"
	"compress/bzip2"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"github.com/arduino/go-paths-helper"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/foundriesio/composeapp/pkg/compose"
	"github.com/foundriesio/composeapp/pkg/publish"
	yaml "github.com/goccy/go-yaml"

	"github.com/arduino/arduino-app-cli/internal/orchestrator/app"
	"github.com/arduino/arduino-app-cli/internal/orchestrator/bricksindex"
	"github.com/arduino/arduino-app-cli/internal/orchestrator/config"
	"github.com/arduino/arduino-app-cli/internal/orchestrator/modelsindex"
	"github.com/arduino/arduino-app-cli/internal/platform"
	"github.com/arduino/arduino-app-cli/pkg/release"
)

// A published app is a compose app: a registry artifact holding the app folder and one plain
// docker-compose.yml, with its images pinned by digest. A device runs it with docker alone, so
// nothing in it may depend on this cli, nor on the board it was published from.

const publishedComposeFileName = "docker-compose.yml"

// publishArch is the architecture of every supported board.
const publishArch = "arm64"

// publishedAppUser is who the services run as. The device groups have no fixed number across OS
// images, so a user relying on them would not reach the devices; root also owns the app folder.
const publishedAppUser = "0:0"

// publishedMounts are the optional host paths a published app keeps: udev, and the socket of the
// router the app reaches its sketch through. The others exist only on some boards, or only while
// a user is logged in.
var publishedMounts = []string{"/run/udev", "/var/run/arduino-router.sock"}

// publishedDeviceMajors are the device numbers the kernel fixes. Any other one is assigned at
// boot: a service needing such a device lists it under devices.
var publishedDeviceMajors = map[string]string{
	"video4linux": "81",
	"alsa":        "116",
	"ttyACM":      "166",
	"ttyUSB":      "188",
	"drm":         "226",
}

// publishedSketchDir is where the app folder holds what the sketch service flashes.
const publishedSketchDir = ".cache/sketch"

// publishFuncs answers the expressions of a compose template without reading this board.
var publishFuncs = template.FuncMap{
	"pathExists":    func(path string) bool { return slices.Contains(publishedMounts, path) },
	"currentUid":    func() string { return "0" },
	"currentGid":    func() string { return "0" },
	"groupID":       func(string) string { return "" },
	"deviceNumbers": func(string, string) []string { return nil },
	"deviceMajor":   func(driver string) string { return publishedDeviceMajors[driver] },
}

type PublishAppRequest struct {
	// Target defaults to the board running the command.
	Target string
	// Ref is where the app is pushed to: host/[repo/]name:tag.
	Ref string
}

type PublishAppResult struct {
	Name   string `json:"name"`
	URI    string `json:"uri"`
	Digest string `json:"digest"`
}

// PublishApp builds an app for the target board and pushes it to a registry as a compose app.
func PublishApp(
	ctx context.Context,
	docker command.Cli,
	provisioner *Provision,
	appToPublish app.ArduinoApp,
	req PublishAppRequest,
	cfg config.Configuration,
	cb func(StreamMessage),
) (PublishAppResult, error) {
	ref, err := compose.ParseAppRef(req.Ref)
	if err != nil {
		return PublishAppResult{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	if ref.Tag == "" || ref.Digest != "" {
		return PublishAppResult{}, fmt.Errorf("%w: %q must end with a tag and have no digest", ErrBadRequest, req.Ref)
	}

	plat, bricksIndex, _, modelsIndex, err := targetIndexes(cfg, docker, req.Target)
	if err != nil {
		return PublishAppResult{}, err
	}
	if err := checkPublishable(ctx, appToPublish, plat, bricksIndex, modelsIndex); err != nil {
		return PublishAppResult{}, err
	}

	workDir, err := cfg.MkTempBuildDir()
	if err != nil {
		return PublishAppResult{}, fmt.Errorf("failed to create the publish dir: %w", err)
	}
	defer func() {
		if err := workDir.RemoveAll(); err != nil {
			slog.Warn("cannot remove the publish dir", slog.String("path", workDir.String()), slog.String("error", err.Error()))
		}
	}()

	// The release build leaves the app folder alone and fills the environment a start would.
	_, stream, err := BuildRelease(ctx, docker, provisioner, appToPublish, BuildReleaseRequest{Target: req.Target}, cfg, cb)
	if err != nil {
		return PublishAppResult{}, err
	}
	appDir := workDir.Join("app")
	if err := unpackRelease(stream, workDir.Join("app"+release.ReleaseArchiveExt), appDir); err != nil {
		return PublishAppResult{}, err
	}
	if err := writePublishedCompose(ctx, appDir, plat, cfg); err != nil {
		return PublishAppResult{}, fmt.Errorf("failed to write the compose file: %w", err)
	}

	digestFile := workDir.Join("digest")
	composeFile := appDir.Join(publishedComposeFileName)
	if err := publish.DoPublish(ctx, ref.Name, appDir.String(), composeFile.String(), ref.String(), digestFile.String(),
		false, []string{publishArch}, nil, "", false, ""); err != nil {
		return PublishAppResult{}, fmt.Errorf("failed to publish the app: %w", err)
	}
	digest, err := digestFile.ReadFile()
	if err != nil {
		return PublishAppResult{}, fmt.Errorf("failed to read the digest of the app: %w", err)
	}
	return PublishAppResult{
		Name:   ref.Name,
		URI:    ref.Spec.Locator + "@" + string(digest),
		Digest: string(digest),
	}, nil
}

// checkPublishable refuses an app needing something a compose app does not carry yet. The
// errors are joined, so that every issue is reported at once.
func checkPublishable(ctx context.Context, arduinoApp app.ArduinoApp, plat platform.Platform, bricksIndex *bricksindex.BricksIndex, modelsIndex *modelsindex.ModelsIndex) error {
	var issues error
	refuse := func(format string, args ...any) {
		issues = errors.Join(issues, fmt.Errorf("%w: cannot publish: "+format, append([]any{ErrBadRequest}, args...)...))
	}

	if _, hasSketch := arduinoApp.GetSketchPath(); hasSketch {
		// Flashing from a container is verified on this board only.
		if plat.BoardName != platform.BoardVentunoQ {
			refuse("the app has a sketch, which is supported for %s only", platform.BoardVentunoQ)
		}
		if arduinoApp.MainPythonFile == nil {
			refuse("the app has a sketch and no python code")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(arduinoApp.Secrets(bricksIndex))) {
		refuse("the app uses the secret %s, which would be readable by anyone who can pull the app", name)
	}

	bricksIndex = bricksIndex.WithAppBricks(arduinoApp.LocalBricks)
	models := modelsIndex.NewLookup()
	for _, brick := range arduinoApp.Descriptor.Bricks {
		// Before the lookup: a third-party brick may not be installed here.
		if bricksIndex.IsFromIndex(brick.ID) {
			refuse("the third-party brick %s is installed on the board, not in the app", brick.ID)
			continue
		}
		definition, found := bricksIndex.FindBrick(brick.ID, brick.Version)
		if !found {
			continue // the build reports it
		}
		modelID := selectedModelID(brick, definition)
		if modelID == "" {
			continue
		}
		model, err := models.ByID(ctx, modelID)
		if err != nil {
			issues = errors.Join(issues, err)
			continue
		}
		if model != nil && (!model.NeedsNoDownload() || model.ModelFolderPath != nil) {
			refuse("the model %s is stored on the board, not in a container image", modelID)
		}
	}
	return issues
}

// unpackRelease saves the release stream to archive and lays it out in appDir as an install does.
func unpackRelease(stream io.ReadCloser, archive, appDir *paths.Path) error {
	defer stream.Close()

	file, err := archive.Create()
	if err != nil {
		return fmt.Errorf("failed to create %s: %w", archive, err)
	}
	_, err = io.Copy(file, stream)
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("failed to write %s: %w", archive, err)
	}
	if err := appDir.MkdirAll(); err != nil {
		return fmt.Errorf("failed to create %s: %w", appDir, err)
	}
	releaseName, err := readReleaseName(archive)
	if err != nil {
		return err
	}
	return extractRelease(archive, releaseName, appDir, appLayout)
}

// writePublishedCompose replaces the compose templates of the unpacked release with the compose
// file of the published app.
func writePublishedCompose(ctx context.Context, appDir *paths.Path, plat platform.Platform, cfg config.Configuration) error {
	arduinoApp, err := app.Load(appDir)
	if err != nil {
		return err
	}

	const projectName = "published"
	env := types.Mapping{
		"APP_HOME":                   appDir.String(),
		"MODELS_PATH":                cfg.ModelsDir().String(),
		"HOST_DSP_INSTALLATION_PATH": "/usr/share/qcom",
	}
	for name := range hostVariables {
		if _, answered := env[name]; !answered {
			env[name] = ""
		}
	}
	prj, err := renderComposeProject(ctx, &arduinoApp, env, projectName, publishFuncs)
	if err != nil {
		return err
	}

	// No model is stored on the device, and docker would create these folders there.
	modelDirs := []*paths.Path{cfg.ModelsDir(), cfg.CustomModelsDir()}
	for name, service := range prj.Services {
		prj.Services[name] = publishedService(service, appDir, modelDirs)
	}
	publishedResourceNames(prj, projectName)

	if _, hasSketch := arduinoApp.GetSketchPath(); hasSketch {
		firmware := arduinoApp.ProvisioningStateDir().Join(ReleaseFirmwareFileName)
		if err := unpackFirmware(firmware, appDir.Join(publishedSketchDir)); err != nil {
			return err
		}
		if err := addSketchService(prj, plat); err != nil {
			return err
		}
	}

	data, err := publishedYAML(prj)
	if err != nil {
		return err
	}
	if err := appDir.Join(publishedComposeFileName).WriteFile(data); err != nil {
		return err
	}
	return removeReleaseFiles(&arduinoApp)
}

// publishedService rewrites a rendered service so that it runs from any folder of any device.
func publishedService(service types.ServiceConfig, appDir *paths.Path, modelDirs []*paths.Path) types.ServiceConfig {
	// The uid the templates give a service, unless its brick states a user.
	if service.User == "1000" {
		service.User = publishedAppUser
	}
	// The AppArmor profile comes with a package of the Arduino OS.
	service.SecurityOpt = slices.DeleteFunc(service.SecurityOpt, func(opt string) bool {
		return opt == "apparmor="+dockerApparmorProfile
	})
	service.Labels = publishedLabels(service.Labels)

	// A brick states its own folder for the custom models.
	if dir := service.Environment["CUSTOM_MODEL_PATH"]; dir != nil && *dir != "" {
		modelDirs = append(slices.Clone(modelDirs), paths.New(*dir))
	}
	volumes := make([]types.ServiceVolumeConfig, 0, len(service.Volumes))
	for _, volume := range service.Volumes {
		if volume.Type == types.VolumeTypeBind {
			if slices.ContainsFunc(modelDirs, func(dir *paths.Path) bool { return isWithin(volume.Source, dir) }) {
				continue
			}
			if isWithin(volume.Source, appDir) {
				volume.Source = "." + strings.TrimPrefix(volume.Source, appDir.String())
			}
		}
		volumes = append(volumes, volume)
	}
	service.Volumes = volumes

	// What is left of the host facts describes the board the app was published from.
	for name := range hostVariables {
		if value := service.Environment[name]; value == nil || *value == "" || name == "APP_HOME" || name == "MODELS_PATH" {
			delete(service.Environment, name)
		}
	}
	return service
}

// addSketchService adds the one-shot service that flashes the microcontroller, and makes the app
// wait for it. It has to run at every start: the sketch waits for the last step of the flash
// script after each boot. A sketch already in flash is not written again.
func addSketchService(prj *types.Project, plat platform.Platform) error {
	const name = "sketch"
	if _, taken := prj.Services[name]; taken {
		return fmt.Errorf("%w: cannot publish: a brick has a service named %q", ErrBadRequest, name)
	}
	main, ok := prj.Services["main"]
	if !ok {
		return errors.New("the compose file has no main service")
	}
	if main.DependsOn == nil {
		main.DependsOn = types.DependsOnConfig{}
	}
	main.DependsOn[name] = types.ServiceDependency{Condition: types.ServiceConditionCompletedSuccessfully, Required: true}
	prj.Services["main"] = main

	// The device brings openocd, as its configuration describes the wiring of the board.
	const openocd = "/opt/openocd"
	gpio := "/dev/" + plat.Micro.ResetPin.Chip
	prj.Services[name] = types.ServiceConfig{
		Name:       name,
		Image:      main.Image, // any image with a libc does, and this one is on the device already
		Entrypoint: types.ShellCommand{openocd + "/bin/openocd"},
		Command: types.ShellCommand{
			"-s", openocd, "-s", openocd + "/share/openocd/scripts", "-f", "openocd_gpiod.cfg",
			"-c", "set filename0 /sketch/loader.elf", "-c", "set filename1 /sketch/sketch.bin",
			"-f", "/sketch/flash_sketch.cfg",
		},
		User:        publishedAppUser,
		CapDrop:     []string{"ALL"},
		NetworkMode: "none",
		Logging:     main.Logging,
		Devices:     []types.DeviceMapping{{Source: gpio, Target: gpio, Permissions: "rw"}},
		Volumes: []types.ServiceVolumeConfig{
			{Type: types.VolumeTypeBind, Source: openocd, Target: openocd, ReadOnly: true, Bind: &types.ServiceVolumeBind{CreateHostPath: false}},
			{Type: types.VolumeTypeBind, Source: "./" + publishedSketchDir, Target: "/sketch", ReadOnly: true},
		},
	}
	return nil
}

// unpackFirmware replaces the firmware file of a release, which only arduino-cli reads, with the
// three files in it that openocd needs.
func unpackFirmware(firmware, destDir *paths.Path) error {
	file, err := firmware.Open()
	if err != nil {
		return fmt.Errorf("failed to open the compiled sketch: %w", err)
	}
	defer file.Close()
	if err := destDir.MkdirAll(); err != nil {
		return err
	}

	missing := map[string]string{".elf": "loader.elf", ".bin": "sketch.bin", ".cfg": "flash_sketch.cfg"}
	reader := tar.NewReader(bzip2.NewReader(file))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to read the compiled sketch: %w", err)
		}
		ext := path.Ext(header.Name)
		name, needed := missing[ext]
		if header.Typeflag != tar.TypeReg || !needed {
			continue
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return fmt.Errorf("failed to read the compiled sketch: %w", err)
		}
		if err := destDir.Join(name).WriteFile(data); err != nil {
			return err
		}
		delete(missing, ext)
	}
	if len(missing) > 0 {
		return fmt.Errorf("the compiled sketch has no %s", strings.Join(slices.Sorted(maps.Keys(missing)), ", "))
	}
	return firmware.Remove()
}

func isWithin(path string, dir *paths.Path) bool {
	rel, err := filepath.Rel(dir.String(), path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// publishedLabels drops the labels this cli finds its apps by: a published app is not one of them.
func publishedLabels(labels types.Labels) types.Labels {
	maps.DeleteFunc(labels, func(name, _ string) bool { return strings.HasPrefix(name, DockerAppLabel) })
	return labels
}

// publishedResourceNames drops the names the loader derived from the project name: the device
// names the project.
func publishedResourceNames(prj *types.Project, projectName string) {
	prj.Name = ""
	for key, network := range prj.Networks {
		if network.Name == projectName+"_"+key {
			network.Name = ""
		}
		network.Labels = publishedLabels(network.Labels)
		prj.Networks[key] = network
	}
	for key, volume := range prj.Volumes {
		if volume.Name == projectName+"_"+key {
			volume.Name = ""
			prj.Volumes[key] = volume
		}
	}
}

func publishedYAML(prj *types.Project) ([]byte, error) {
	data, err := prj.MarshalYAML()
	if err != nil {
		return nil, err
	}
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}

	// The compose loader of the device reads a device as a string only.
	services, _ := document["services"].(map[string]any)
	for name, service := range prj.Services {
		if len(service.Devices) == 0 {
			continue
		}
		devices := make([]string, 0, len(service.Devices))
		for _, device := range service.Devices {
			devices = append(devices, device.Source+":"+device.Target+":"+device.Permissions)
		}
		services[name].(map[string]any)["devices"] = devices
	}

	if data, err = yaml.Marshal(document); err != nil {
		return nil, err
	}
	// docker compose interpolates the file it is given: a $ left as it is would be substituted.
	return bytes.ReplaceAll(data, []byte("$"), []byte("$$")), nil
}

// removeReleaseFiles removes what only an install of a release reads. The manifest also states
// when the build ran, which would give the same app a new digest at every publish.
func removeReleaseFiles(arduinoApp *app.ArduinoApp) error {
	stateDir := arduinoApp.ProvisioningStateDir()
	files := paths.PathList{
		arduinoApp.FullPath.Join(app.ReleaseManifestFileName),
		arduinoApp.AppComposeTemplateFilePath(),
		arduinoApp.AppComposeOverrideTemplateFilePath(),
		stateDir.Join("compose"),
	}
	lists, err := stateDir.ReadDir(paths.FilterPrefixes("bricks-list", "models-", "frozen-"))
	if err != nil {
		return err
	}
	for _, file := range append(files, lists...) {
		if err := file.RemoveAll(); err != nil {
			return err
		}
	}
	return nil
}
