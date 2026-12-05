# Анализ и восстановление алертов

Оба Helm-флага по умолчанию выключены. Компоненты используют namespace релиза Wall. Пользователи сохраняют существующие роли и scope Штурвала.

## Read-only

1. После push в `main` задача `planner` публикует протестированный образ с тегом `planner-sha-<commit>` в существующий GHCR-пакет Wall. Возьмите ссылку с digest из сводки задачи и укажите её в `analysis.image`. Для своего реестра используйте `docker build -f planner/Dockerfile -t <registry>/alert-wall-planner:<tag> .`.
2. Включите Shturval OIDC и scoped authorization. Создайте Secret, указанный в `analysis.secretName`, с ключами `planner-token` и `model-gateway-token`. Первый ключ — случайный общий токен Wall и планировщика. Второй даёт доступ к модели через внутренний шлюз.
3. Настройте `analysis.modelGateway` с адресом OpenAI-совместимого API, моделью вида `openai/<model>`, namespace, совпадающими labels подов шлюза и их портом. Для DNS с другими labels адаптируйте NetworkPolicy под свой кластер.
4. Включите `analysis.enabled`. Откройте Wall и разберите один алерт, группу или стек. В контекст уходят имена и состояние выбранных алертов, ограниченные метрики и, при настроенном пилоте, сводка об eligible Deployment. Отчёт и использованные доказательства сохраняются на отдельном PVC.

API Wall — `POST /api/analyses`, `GET /api/analyses/{id}` и, для восстановления, `POST /api/analyses/{id}/approve`. Доступ к сохранённому отчёту сохраняется у инициатора, пока действуют необходимые scope.

### OpenRouter в sion2k-cluster

Кластерный overlay задаёт бесплатную модель `openai/baidu/ernie-5.5-flash-preview:free`. Планировщик получает ключ из `openai-tokens`, поле `openrouter`. Secret `shturval-alert-wall-analysis` содержит только общий `planner-token`. Сетевое правило Cilium разрешает планировщику HTTPS до `openrouter.ai` и DNS-резолвинг этого имени.

### Ollama в sion2k-cluster

Для первого выката можно выбрать установленную локальную модель `qwen3:8b`. В `values-cluster.yaml` используйте параметры ниже и замените `<digest>` на digest из задачи `planner`.

```yaml
analysis:
  enabled: true
  image: ghcr.io/vutratenko/shturval-alert-wall@sha256:<digest>
  secretName: shturval-alert-wall-analysis
  modelGateway:
    url: http://openclaw-openclaw-stack-ollama.openclaw.svc:11434/v1
    model: openai/qwen3:8b
    namespace: openclaw
    podSelector:
      app.kubernetes.io/component: ollama
      app.kubernetes.io/instance: openclaw
    port: 11434
remediation:
  enabled: false
```

Для локального Ollama значение `model-gateway-token` может быть `ollama`. Secret создаётся в namespace `shturval-alert-wall`, а `planner-token` должен быть случайным. Для другой модели на том же сервисе поменяйте только `model`, сохранив префикс `openai/`. Облачные модели обрабатывают контекст алертов вне кластера. [Совместимость Ollama с OpenAI API](https://docs.ollama.com/api/openai-compatibility)

## Пилот RW

Исполнитель пилота подключается к API того кластера, в котором работает Wall. Установите `remediation.cluster` в его канонический ID в Штурвале. Для read-only анализа доступно несколько кластеров. Для перезапуска конфиг ограничивает один кластер, один namespace и именованный список Deployments.

1. В тестовом namespace выберите Deployment с RollingUpdate, минимум двумя репликами и `maxUnavailable` не больше одной реплики. Укажите его в `remediation.deployments`. Если рабочая нагрузка под управлением GitOps, проверьте, как он обрабатывает аннотацию `alert-wall.shturval.tech/restart-request`.
2. Доверенный monitoring pipeline должен проставлять `alert_wall_restart_deployment` только для алертов с подтверждённой связью с этим Deployment. Защитите этот label и канонические `cluster` и `namespace` от подмены источниками алертов.
3. Сверьте `remediation.identity.users` (OIDC `sub` → Kubernetes username) и `remediation.identity.groups` (claim Штурвала → Kubernetes group) с реальной пользовательской идентичностью в этом кластере. Укажите только соответствия, проверенные по штатному доступу оператора. При изменении отображения обновите настройки. SAR проверяет `get` и `patch` именно для этой идентичности и этого Deployment.
4. Укажите Secret с ключом `executor-token`, отдельным от токена планировщика. В `remediation.apiCIDRs` и `apiPorts` укажите только адреса и порты API, которые видит CNI. Для admission policy требуется Kubernetes 1.30+.
5. Включите `remediation.enabled` на тестовом Штурвале. Проверьте с учётной записью на чтение и с учётной записью оператора. Сверьте, что разрешённый запрос изменил только аннотацию Pod template и что admission policy под текущей версией Kubernetes прошла проверку типов. Проверьте недоступность Kubernetes API из Pod планировщика через действующую сетевую политику.

В интерфейсе подтверждение относится к одному Deployment и действует десять минут. Закрытие вкладки не отзывает принятую заявку. При неопределённом исходе Wall сверяет аннотацию заявки с Kubernetes. Повторный клик возвращает текущий статус, а повторную запись после таймаута система не отправляет. Результат rollout и состояние алерта показаны отдельно.

Для остановки пилота выключите `remediation.enabled`. PVC анализа остаётся в релизе при включённом `analysis.enabled`. Сохраните резервную копию перед удалением PVC или отключением анализа через GitOps-приложение с prune.

## Пошаговое read-only расследование

Wall передаёт контекст действующей серверной OIDC-сессии. Преобразование `sub` и `claims` в Kubernetes username и groups сверяется с конфигурацией `controlplane-oidc-nci` и issuer Wall. Если конфигурация недоступна или её правила не совпадают, отчёт содержит данные алерта и причину остановки. Срок жизни пользовательского контекста определяется сессией Wall.

Reader работает в namespace Wall. Он выполняет `LocalSubjectAccessReview` в namespace алерта до каждого чтения. Wall повторно проверяет права пользователя при выдаче ранее собранных доказательств. Для каждого namespace стека модель получает свой набор алертов и доказательств. Алерты без namespace или из другого кластера разбираются по данным мониторинга.

1. Опубликуйте новый Wall через CI с выключенным `analysis.investigation.enabled`. Сохраните закреплённый образ планировщика и настройки модели.
2. Создайте Secret `shturval-alert-wall-reader` с отдельным случайным ключом `reader-token` в namespace Wall. Укажите целевой кластер и порты Kubernetes API. В Cilium используйте `ciliumKubeAPIServer: true`, в других CNI укажите `apiCIDRs`, видимые из пода. Включите `readerEnabled` при выключенном `enabled`.
3. Проверьте, что Reader может читать разрешённые типы ресурсов и создавать `LocalSubjectAccessReview` в целевых namespace. Проверьте отказ для Secret, изменения Deployment и `pods/exec`. Проверьте доступ Wall к именованной конфигурации OIDC.
4. Сверьте имя и группы с `kubectl auth whoami` для двух действующих пользователей Штурвала с разными правами. Проверьте ожидаемые решения для этих пользователей в двух namespace и повторный отказ после отзыва доступа. После проверок включите `enabled` для новых расследований. Держите `remediation.enabled` в значении `false`.
5. Проверьте разбор HPA → Deployment → ReplicaSet → Pod через браузер. Отчёт должен показывать источник наблюдений и сохранять уже собранные доказательства при ошибке модели, пока у пользователя есть права на их чтение.

Для отката выключите только `analysis.investigation.enabled`. При сохранённом `readerEnabled` Wall может перепроверять доступ к уже собранным доказательствам. Существующий PVC используется в обоих режимах.
