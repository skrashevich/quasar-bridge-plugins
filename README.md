# Расширения Quasar Bridge

В веб-панели откройте **Расширения → Каталог**, выберите **Подробнее** и подтвердите установку. На колонку загружается только программа для её архитектуры.

**Программы работают с правами Bridge.** Устанавливайте расширения только из источников, которым доверяете.

[Установка и обновление](https://github.com/skrashevich/quasar-bridge/blob/5e659dd9dd98ce08c1d6080f17b62b2e268cab8d/docs/plugins.md) · [Предложить расширение](https://github.com/skrashevich/quasar-bridge-plugins/blob/5db4ecdc863bdfbbf6b3658033135bd2adf8d83e/plugins/catalog/README.md) · [Индекс JSON](catalog-platforms.json) · [Для старых версий](catalog.json)

## Плагины для колонки

| Расширение | Экосистемы | Описание | Выпуск |
| --- | --- | --- | --- |
| AirPlay | все | Принимает звук с телефона или компьютера по локальной сети. Поддерживает голосовое управление и сохраняет данные сопряжения. | [1.4.0](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/airplay-v1.4.0) |
| Xiaomi AS09A · Маруся | marusia | Подключает Xiaomi AS09A VER0201 к Bridge. В локальной сессии поддерживает диалог, плеер, объявления, таймер и подсветку. | [0.9.0](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/as09a-v0.9.0) |
| RuBERT Tiny | все | Локальная классификация русских фраз. Выбирает Алису, языковую модель, умный дом или разрешённую команду. | [1.0.0](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/rubert-v1.0.0) |
| SoundCloud | все | Поиск треков, исполнителей, альбомов и плейлистов SoundCloud. Очередь и управление плеером колонки. Личная библиотека доступна после входа. | [1.3.0](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/soundcloud-v1.3.0) |
| Subsonic | все | Музыка с вашего сервера Subsonic. Поиск треков, альбомов и исполнителей, плейлисты, избранное и управление очередью на колонке. | [1.1.0](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/subsonic-v1.1.0) |
| TinyASR | все | Распознаёт русскую, английскую и украинскую речь на колонке. Модель и детектор конца фразы входят в пакет. | [1.0.4](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/tinyasr-v1.0.4) |
| YouTube Music | все | Поиск, очередь и управление YouTube Music. Встроенный ytm-alice для Станции 2 и Xiaomi AS09A. | [1.3.0](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/yt-music-v1.3.0) |

## Примеры для разработчиков

Тестовые плагины для изучения протокола и разработки собственных расширений.

| Расширение | Экосистемы | Описание | Выпуск |
| --- | --- | --- | --- |
| Приветствие | все | Здоровается и прощается без сети. Встроенный пример на sh. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/bridge-hello-v1.0.1) |
| Длина фразы | все | Считает слова или символы во всей голосовой команде вместе с префиксом. | [1.0.2](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/count-question-v1.0.2) |
| Счётчик | все | Считает подходы, круги или чашки кофе. Значение сохраняется между вызовами. Требуются sh и mv. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/counter-v1.0.1) |
| Список покупок | все | Запоминает до 50 покупок на устройстве с Bridge. Можно добавлять и вычёркивать по одному названию или прочитать весь список. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/shopping-list-v1.0.1) |
| Состояние колонки | все | Проверяет свободное место, доступную память и время работы на устройстве с Bridge. Нужны sh, df, awk и Linux с /proc. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/station-status-v1.0.1) |
| Секундомер | все | Засекает время и считает круги. Работает до остановки или перезапуска Bridge. | [1.0.1](https://github.com/skrashevich/quasar-bridge-plugins/releases/tag/stopwatch-v1.0.1) |
