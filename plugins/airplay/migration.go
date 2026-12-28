package main

import (
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
)

// Keep the old pairing store in place, including HomeKit keys. Neither the
// storage path nor the command to execute is an editable plugin setting.
type legacyPaths struct {
	DataDir string `json:"data_dir"`
	Aplay   string `json:"aplay"`
}

const legacyFile = "legacy.json"

// migrate runs in the plugin's own data directory, without starting a receiver.
func migrate(old Config, out io.Writer) error {
	settings := map[string]string{
		"name": old.Name, "interface": old.Interface, "listen_address": old.ListenAddress, "device": old.Device,
		"delay_ms": "", "volume_db": "",
	}
	if old.OutputDelayMS != nil {
		settings["delay_ms"] = strconv.Itoa(*old.OutputDelayMS)
	}
	if old.InitialVolumeDB != nil {
		settings["volume_db"] = strconv.FormatFloat(*old.InitialVolumeDB, 'f', -1, 64)
	}
	if old.DataDir != "" || old.Aplay != "" {
		b, err := json.Marshal(legacyPaths{DataDir: old.DataDir, Aplay: old.Aplay})
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(".", ".legacy-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(b)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			return err
		}
		if err = os.Rename(f.Name(), legacyFile); err != nil {
			return err
		}
	}
	data, err := json.Marshal(map[string]any{"status": map[string]any{"state": "stopped", "settings": settings}})
	if err != nil {
		return err
	}
	_, err = out.Write(append(data, '\n'))
	return err
}

func receiverConfig(c Config) (Config, error) {
	// Older Bridge builds supply the original configuration directly.
	if c.DataDir == "" {
		var paths legacyPaths
		b, err := os.ReadFile(legacyFile)
		if err == nil {
			if json.Unmarshal(b, &paths) != nil {
				return c, errors.New("Не удалось прочитать пути прежнего приёмника AirPlay.")
			}
			c.DataDir, c.Aplay = paths.DataDir, paths.Aplay
		} else if !errors.Is(err, os.ErrNotExist) {
			return c, err
		}
		if c.DataDir == "" {
			c.DataDir, err = os.Getwd()
			if err != nil {
				return c, err
			}
		}
	}
	if c.Name != "" && (len(c.Name) > 63 || strings.TrimSpace(c.Name) == "" || strings.ContainsAny(c.Name, "\r\n\x00")) {
		return c, errors.New("Проверьте имя приёмника AirPlay.")
	}
	if c.ListenAddress != "" {
		if _, _, err := net.SplitHostPort(c.ListenAddress); err != nil {
			return c, errors.New("Укажите адрес и порт, например :7000.")
		}
	}
	if c.Delay != "" {
		v, err := strconv.Atoi(c.Delay)
		if err != nil || v < 0 || v > 5000 {
			return c, errors.New("Укажите задержку от 0 до 5000 мс.")
		}
		c.OutputDelayMS = &v
	}
	if c.Volume != "" {
		v, err := strconv.ParseFloat(c.Volume, 64)
		if err != nil || math.IsNaN(v) || v < -144 || v > 0 {
			return c, errors.New("Укажите громкость от −144 до 0 дБ.")
		}
		c.InitialVolumeDB = &v
	}
	return c, nil
}
