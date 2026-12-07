# Проверка работы кластера

## Подготовка

Выполнить DEPLOYMENT.md. Открыть терминал с `CLUSTER_TOKEN`, настроить SSH-туннель к контроллеру и сохранить функцию:

```sh
export API=http://127.0.0.1:8080
status() { curl --fail -sS -H "Authorization: Bearer $CLUSTER_TOKEN" "$API/status"; }
scale() { curl --fail -sS -H "Authorization: Bearer $CLUSTER_TOKEN" \
  -H 'Content-Type: application/json' -X POST -d "{\"replicas\":$1}" "$API/services/demo/scale"; }
status
```

Для наглядного вывода использовать `status | python3 -m json.tool` или jq, если установлены. Сервис из bootstrap имеет autoscale=false, чтобы ручные сценарии были предсказуемыми. После событий подождать несколько циклов: healthy должен стать равен desired.

## Проверки

| № | Действие | Ожидаемый результат |
|---|---|---|
| 1 | Запустить контроллер vm1 и агент vm2 | desired=3, healthy=3; workload работает на vm2 |
| 2 | `scale 5` | desired=5, затем healthy=5 |
| 3 | `scale 2` | desired=2, затем healthy=2; лишние процессы завершены |
| 4 | Подключить агент vm3 и выполнить `scale 6` | node3 online; размещение 3+3 на vm2/vm3 |
| 5 | На vm2 выполнить `sudo kill -9 PID` для workload | В событиях disappeared; замена с новым ID/PID; healthy=6 |
| 6 | Выключить vm2 целиком | vm2 Stopped, node2 offline; шесть здоровых реплик на vm3 |
| 7 | Запустить vm2 | Агент поднимается через systemd; размещение снова 3+3 |
| 8 | Запросы к `/proxy/demo/work?ms=100` | Разные replica_id/node_id, доступ через gateway |
| 9 | Перезапустить контроллер через systemctl | Desired и ID работающих процессов сохраняются |

При `Restart=always` команда `systemctl kill` агента вызовет его перезапуск; для длительного отсутствия агента использовать `systemctl stop`, а для кейса потери хоста — выключить vm2. Контроллер находится на vm1: отключать её для проверки потери рабочей ноды нельзя без одновременной потери gateway.

PID брать из `/status` и применять команду на **той ноде**, где находится реплика. Новый ID при восстановлении ожидаем: это новый процесс. Offline-ноды остаются в карте с последней известной информацией, чтобы отказ был виден.

## Автомасштабирование

Включить политику, не меняя launch-конфигурацию:

```sh
curl --fail -H "Authorization: Bearer $CLUSTER_TOKEN" -H 'Content-Type: application/json' \
  -X PUT "$API/services/demo" -d '{
    "replicas":2,
    "launch":{"executable":"/opt/barecluster/barecluster","args":["workload"]},
    "autoscale":{"enabled":true,"min":2,"max":6,"target_inflight":2}
  }'
python3 scripts/load.py --url "$API/proxy/demo/work?ms=1000" --clients 24 --seconds 30
```

Параллельно наблюдать `/status`: inflight увеличится, desired вырастет до max. После окончания нагрузки desired постепенно уменьшается до min, приблизительно по одной реплике за 8 секунд в исправном кластере. Метрика — одновременно обрабатываемые запросы, а не CPU.

Для остановки отключить autoscale и задать ноль:

```sh
curl --fail -H "Authorization: Bearer $CLUSTER_TOKEN" -H 'Content-Type: application/json' \
  -X PUT "$API/services/demo" -d '{"replicas":0,
    "launch":{"executable":"/opt/barecluster/barecluster","args":["workload"]}}'
```

## Результаты

`make demo` проверяет взаимодействие процессов на одном хосте. `make vm-test` выполняет сценарии на трёх ВМ: выделенном контроллере и двух рабочих нодах. Перед проверкой отключения vm2 обе рабочие ноды должны быть online.

Снимки `/status`, состояние гипервизора, журнал systemd и проверка размещения конфигураций сохраняются в `artifacts/vm-demo/`. Проверка `config-placement.json` подтверждает отсутствие конфигураций workload на ВМ агентов. Настройки самого агента находятся в `agent.env`; параметры запуска workload поступают по HTTP.
