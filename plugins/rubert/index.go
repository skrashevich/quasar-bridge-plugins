package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
)

// Build the example index with the same quantized encoder as the device.
func buildIndex(dir string) error {
	m, err := loadEncoder(dir)
	if err != nil {
		return err
	}
	c := classifier{encoder: m}
	rows := map[string][]vector{}
	lines := strings.Split(examples, "\n")
	for _, line := range lines {
		key, text, _ := strings.Cut(line, "\t")
		v := c.embed(m.tokenize(text))
		rows[key] = append(rows[key], v)
		for j, x := range v {
			c.mean[j] += x / float32(len(lines))
		}
	}
	f, err := os.Create(filepath.Join(dir, "index.bin"))
	if err != nil {
		return err
	}
	defer f.Close()
	write := func(v any) error { return binary.Write(f, binary.LittleEndian, v) }
	if err = write(c.mean); err != nil {
		return err
	}
	for _, key := range []string{"llm", "home", "yandex"} {
		if err = write(uint32(len(rows[key]))); err != nil {
			return err
		}
		for _, row := range rows[key] {
			if err = write(c.center(row)); err != nil {
				return err
			}
		}
	}
	return f.Sync()
}

const examples = `llm	придумай историю про котёнка
llm	напиши длинную сказку про льва
llm	сочини рассказ о путешествии
llm	напиши поздравление с юбилеем
llm	найди ошибку в функции
llm	напиши письмо коллегам
llm	составь план поездки на неделю
llm	ответь голосом захара
llm	найди в истории что я спрашивал
llm	подбери ноутбук до тысячи долларов и сравни модели
llm	придумай загадку
llm	сочини колыбельную
llm	сочини короткую сказку про луну
llm	сочини смешную сказку
llm	придумай новую сказку про роботов
llm	придумай историю
llm	разбери причины ошибки в коде
llm	сочини музыку к фильму
llm	сравни три варианта и предложи лучший
llm	придумай сценарий праздника
llm	найди в истории запросов
llm	прочитай текст по ссылке
llm	расскажи сказку собственного сочинения
llm	составь меню на неделю с учётом аллергии
llm	произнеси фразу голосом робота
llm	спроси у локальной модели
llm	напиши небольшую программу
llm	напиши письмо
llm	объясни на примере кода
llm	озвучь с эффектом эха
home	включи лампу в спальне
home	какая температура в детской
home	выключи розетку
home	включи вентилятор на кухне
home	установи яркость на пятьдесят процентов
home	замок на двери закрыт
home	какая влажность в спальне
home	выключи кондиционер в кабинете
home	отключи обогреватель
home	увеличь яркость лампы
home	поставь отопление на двадцать градусов
home	включи чайник
home	включи свет
home	зажги свет в комнате
home	включи люстру
home	открой жалюзи
home	приглуши свет
home	выключи все розетки
home	включи увлажнитель
home	включи кондиционер
home	проверь датчик движения
home	температура в комнате
home	установи температуру в спальне
home	установи синий цвет лампы
home	включи розетку на балконе
home	свет включен
home	закрыты ли окна
home	сделай свет ярче
home	запусти уборку квартиры
home	включи телевизор
yandex	здравствуй
yandex	доброе утро
yandex	что ты умеешь
yandex	сколько сейчас времени
yandex	поставь таймер на три минуты
yandex	включи радио
yandex	сколько будет три плюс три
yandex	что такое радуга
yandex	объясни почему светит солнце
yandex	какая столица франции
yandex	как образуются звёзды
yandex	поставь песню лето
yandex	привет
yandex	привет привет
yandex	добрый день
yandex	сколько будет два плюс два
yandex	поставь таймер
yandex	сколько до будильника
yandex	сколько времени
yandex	поставь музыку на кухне
yandex	температура на улице
yandex	объясни что такое интернет
yandex	сколько километров до солнца
yandex	включи сказку про колобка
yandex	кто написал войну и мир
yandex	что такое умный дом
yandex	что такое нейросеть
yandex	что нового
yandex	переведи на английский
yandex	скажи шепотом`
