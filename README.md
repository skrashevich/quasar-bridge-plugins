# Расширения Quasar Bridge

В веб-панели откройте **Расширения → Каталог**, выберите **Подробнее** и подтвердите установку. На колонку загружается только программа для её архитектуры.

**Программы работают с правами Bridge.** Устанавливайте расширения только из источников, которым доверяете.

[Установка и обновление](https://github.com/skrashevich/quasar-bridge/blob/5e659dd9dd98ce08c1d6080f17b62b2e268cab8d/docs/plugins.md) · [Предложить расширение](https://github.com/skrashevich/quasar-bridge-plugins/blob/36f66f35dd871554638935edb184b83f11d379b0/plugins/catalog/README.md) · [Индекс JSON](catalog.json)

## Плагины для колонки

| Расширение | Описание | Выпуск |
| --- | --- | --- |
| AirPlay | Принимает звук с телефона или компьютера по локальной сети. Поддерживает голосовое управление и сохраняет данные сопряжения. | [1.2.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/airplay-v1.2.1) |
| RuBERT Tiny | Локальная классификация русских фраз. Выбирает Алису, языковую модель, умный дом или разрешённую команду. | [1.0.0](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/rubert-v1.0.0) |
| SoundCloud | Поиск треков, исполнителей, альбомов и плейлистов SoundCloud. Очередь и управление плеером колонки. Личная библиотека доступна после входа. | [1.1.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/soundcloud-v1.1.1) |
| TinyASR | Распознаёт русскую, английскую и украинскую речь на колонке. Модель и детектор конца фразы входят в пакет. | [1.0.3](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/tinyasr-v1.0.3) |
| YouTube Music | Поиск, очередь и управление YouTube Music. В комплект для Станции 2 входит плеер ytm-alice 0.7.8. | [1.1.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/yt-music-v1.1.1) |

## Примеры для разработчиков

Тестовые плагины для изучения протокола и разработки собственных расширений.

| Расширение | Описание | Выпуск |
| --- | --- | --- |
| Приветствие | Здоровается и прощается без сети. Встроенный пример на sh. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/bridge-hello-v1.0.1) |
| Длина фразы | Считает слова или символы во всей голосовой команде вместе с префиксом. | [1.0.2](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/count-question-v1.0.2) |
| Счётчик | Считает подходы, круги или чашки кофе. Значение сохраняется между вызовами. Требуются sh и mv. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/counter-v1.0.1) |
| Список покупок | Запоминает до 50 покупок на устройстве с Bridge. Можно добавлять и вычёркивать по одному названию или прочитать весь список. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/shopping-list-v1.0.1) |
| Состояние колонки | Проверяет свободное место, доступную память и время работы на устройстве с Bridge. Нужны sh, df, awk и Linux с /proc. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/station-status-v1.0.1) |
| Секундомер | Засекает время и считает круги. Работает до остановки или перезапуска Bridge. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/stopwatch-v1.0.1) |
