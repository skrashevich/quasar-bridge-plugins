# Расширения Quasar Bridge

[Каталог](https://github.com/skrashevich/quasar-bridge-plugins/tree/plugin-catalog) · [Выпуски](https://github.com/skrashevich/quasar-bridge-plugins/releases) · [Руководство разработчика](plugins/README.md) · [Заявка в каталог](plugins/catalog/README.md)

## Установка на колонку

В веб-панели [Quasar Bridge](https://github.com/skrashevich/quasar-bridge) откройте **Расширения → Каталог**. Выберите расширение, прочитайте инструкцию, проверьте настройки и подтвердите установку. Для установки напрямую используйте **Добавить из GitHub** и укажите `skrashevich/quasar-bridge-plugins`. Для YouTube Music и SoundCloud нужна сборка Bridge с поддержкой пакетов для конкретных устройств.

Программы запускаются с правами Bridge. Проверяйте источник перед установкой. У каждого плагина свои настройки, версия и обновления.

| Плагин | Что умеет |
| --- | --- |
| [AirPlay](plugins/airplay) | Принимать звук с телефона или компьютера |
| [SoundCloud](plugins/examples/soundcloud) | Искать и воспроизводить музыку, управлять очередью и личной библиотекой |
| [YouTube Music](plugins/examples/yt-music) | Управлять музыкой и очередью. В пакет для Станции 2 включён ytm-alice |
| [Список покупок](plugins/examples/shopping-list) | Хранить покупки между вызовами |
| [Секундомер](plugins/examples/stopwatch) | Измерять время и считать круги |
| [Состояние колонки](plugins/examples/station-status) | Показывать свободное место, память и время работы |
| [Счётчик](plugins/examples/counter) | Увеличивать, уменьшать и читать значение |
| [Длина фразы](plugins/template/go) | Считать слова и символы |
| [Приветствие](plugins/template/sh) | Поздороваться или попрощаться |

## Разработка и публикация

Используйте [шаблоны](plugins/README.md), [описание сервисов](plugins/services.md), [схему манифеста](plugins/plugin.schema.json) и [формат пакета](plugins/bundles.md). Для нескольких расширений в одном репозитории есть [шаблон коллекции](plugins/template/collection).

Для проверки нужны Go версии из `go.mod`, Python 3, Git, UPX, curl, zstd и patch. Пакет для Станции 2 собирается из закреплённых исходников и проверенных по SHA-256 компонентов. Из чистого checkout выполните

```sh
go test ./...
go -C plugins/catalog test ./...
python3 scripts/publish-plugins.py build
```

В `dist/plugins/<id>/` появятся файлы для установки. Для проверки каталога используется та же версия кода Bridge, которая закреплена в [модуле сборщика](plugins/catalog/go.mod).

[GitHub Actions](.github/workflows/plugin-catalog.yml) проверяет PR без права публикации. В `main` увеличьте версию изменённого плагина в манифесте. После успешной сборки workflow создаст недостающие выпуски `<id>-vX.Y.Z` в этом репозитории и проверит все файлы перед обновлением [индекса](https://raw.githubusercontent.com/skrashevich/quasar-bridge-plugins/plugin-catalog/catalog.json). Существующие версии не перезаписываются. По понедельникам и четвергам workflow продлевает срок действия индекса.

Для стороннего плагина оставьте код и выпуски в собственном репозитории. Чтобы попасть в каталог, отправьте [заявку](plugins/catalog/README.md) с адресом репозитория, тегом и SHA-256 манифеста.

## Происхождение

Первые восемь выпусков перенесены из [Quasar Bridge](https://github.com/skrashevich/quasar-bridge/commit/6a65955cde2f6cd236a56db5809e3130a1af395b) без изменения файлов. Версия 1.0.0 YouTube Music остаётся доступна для внешнего плеера. В каталоге используется версия 1.1.0. Для остальных перенесённых выпусков [контрольные суммы](plugins/catalog/imported.json) фиксируют исходники и манифесты до следующего повышения версии.

[Apache-2.0](LICENSE) · [NOTICE](NOTICE) · [Уведомления о зависимостях](THIRD_PARTY_NOTICES)
