# Guía de Fulcro: reparto de modelos entre GPUs, carga y novedades

Fulcro es nuestro fork de llama-swap para servir modelos llama.cpp en **dos Tesla P40 de 24 GiB dentro de
un contenedor LXC**, con poca RAM en el host. Esta guía explica cómo decide dónde carga cada modelo, cómo
se configura y qué se ha incorporado respecto a llama-swap original. Referencias en inglés más detalladas:
[capacity-placement](../kb/guides/operations/capacity-placement.md),
[placement-api](../development/placement-api.md) y [model-manager](../kb/guides/operations/model-manager.md).

---

## 1. Idea general

Cada modelo declara **cuánta VRAM necesita** (`placement.singleMiB`, o `splitMiB` si se reparte entre las dos
tarjetas). El router conoce **cuánta VRAM libre real tiene cada GPU** (la lee del driver) y, ante cada petición,
elige la tarjeta donde cabe. Si no cabe en ninguna, **desaloja** un modelo inactivo o **encola** la petición.

Esto sustituye al modo antiguo de llama-swap (`capacities`/`pools` con números enteros por GPU y
`CUDA_VISIBLE_DEVICES` fijo en cada modelo): ya no hace falta fijar una tarjeta por modelo.

## 2. Qué pasa con una petición (de principio a fin)

1. **¿Hay ya una copia del modelo cargada y con una ranura libre?** → se envía ahí inmediatamente.
   Esto **no depende** de la contabilidad de memoria: una instancia lista con ranuras libres siempre atiende
   (solo una GPU caída o sospechosa lo bloquea). Así se arregló el incidente de las peticiones colgadas.
2. **Si no hay copia lista**, el planificador busca una GPU con memoria efectiva suficiente:
   `memoria efectiva = capacidad − margen − VRAM ajena − memoria de nuestros modelos − reservas en curso`.
   Si cabe, la reserva y arranca `llama-server` en esa GPU.
3. **Si no cabe en ninguna**, busca víctimas: modelos **inactivos** (sin peticiones en curso), no protegidos,
   según la política de desalojo (`lru` por defecto: el que lleva más tiempo sin usarse). Los para, confirma
   que han salido, y carga el nuevo. La parada se hace **fuera del bucle del router**, para que el resto de
   peticiones siga avanzando mientras tanto.
4. **Si no se puede desalojar** (todo ocupado o activo), la petición **espera en cola** hasta que se libere
   algo, con un plazo (`queueTimeoutSeconds`). Al caducar, el cliente recibe un error en vez de colgarse.
5. **`serialLoads: true`**: mientras un modelo grande está cargando, otra carga grande (> 2 GiB) espera a que
   termine; los modelos pequeños (≤ 2 GiB) pueden cargar en paralelo. Evita picos de RAM/disco en el host.
   En la interfaz, el modelo que espera aparece como **`queued (waiting for X to load)`** (punto ámbar) y pasa
   a **`starting`** cuando empieza su carga.

## 3. Capacidad leída del driver (R24)

- Cada segundo se consulta `nvidia-smi` (`memory.total`, `memory.used`, `memory.reserved` y los procesos que
  usan cada GPU). **Capacidad = total − reservada por el driver.** En las P40 sale **24438 MiB**.
- `marginMiB` es colchón de seguridad por GPU. En producción **374 MiB**: con el antiguo 512 los modelos de
  24064 MiB no cabrían (24438 − 512 < 24064).
- **VRAM ajena** (procesos que no son nuestros, por ejemplo otro programa usando la tarjeta) se descuenta en vivo.
- **Contenedor LXC**: `nvidia-smi` devuelve PIDs del host, que dentro del contenedor no existen, así que no
  se puede saber por PID qué proceso es nuestro. Por eso la memoria de procesos no identificados en una GPU
  se atribuye primero a **nuestras instancias de esa misma GPU** hasta su tamaño esperado; solo el exceso
  cuenta como ajeno, y nuestra propia memoria **nunca** puede dejar la capacidad en negativo.
  Si no se puede atribuir con fiabilidad, la admisión de cargas nuevas usa la **memoria libre real del driver**
  más las reservas pendientes (modo conservador).
- Antes de la primera muestra no se bloquea ni se avisa de "GPU ausente".
- Cada GPU se consulta con su propio plazo: una tarjeta lenta no deja sin datos a la otra.
- **GPU sospechosa / caída**: si la consulta falla 2 veces seguidas (o 4 por tiempo agotado) la GPU pasa a
  *offline* y no recibe cargas; vuelve tras 3 consultas correctas. Útil ante un Xid 79 (caída del bus).
- Si en la config se pone `capacityMiB` explícito, se respeta ese presupuesto en vez del del driver.

## 4. Memoria de cada modelo y ranuras

- `singleMiB`: VRAM total del modelo en **una** GPU (pesos + caché KV + buffers). Mídela cargándolo y
  mirando `nvidia-smi`; súmale un poco. Valores medidos en producción (131072 de contexto, KV q8_0):
  Qwen4-35B UD-IQ2_XS ≈ 14700 MiB (config 15360), Ornith-1.5-35B IQ4_XS ≈ 19708 (20480),
  Tiel-Coder-35B IQ4_XS ≈ 18432 (19200).
- `splitMiB`: mapa `UUID → MiB` para modelos repartidos entre las dos tarjetas.
- **Memoria aprendida**: tras cargar, el router anota lo que realmente usó cada modelo **por GPU y por
  contexto efectivo**, y lo usa en las siguientes decisiones.
- **Ranuras** (peticiones simultáneas por instancia) = valor de `-np` de llama-server. Si el `-np` aparece
  repetido (por ejemplo uno en una macro y otro en el modelo) **vale el último**, igual que en llama-server.
  Lo mismo con `--split-mode` y con `-c`/`--ctx-size` (incluidas las formas `--ctx-size=N` y `-cN`).

## 5. Configuración

Bloque del router (producción):

```yaml
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          queueTimeoutSeconds: 600     # por defecto 120; 0 = valor por defecto
          evictionPolicy: lru          # lru (por defecto) o demand
          gpus:
          - uuid: GPU-<uuid-de-la-gpu-0>   # nvidia-smi -L
            marginMiB: 374             # sin capacityMiB → capacidad leída del driver
          - uuid: GPU-<uuid-de-la-gpu-1>
            marginMiB: 374
  scheduler:
    use: fifo
    settings:
      fifo:
        serialLoads: true
```

Otras opciones de `placement`: `maxQueuedRequestsPerModel` (por defecto 10), `loadMaxAgeSeconds` (5),
`externalMiB` por GPU (VRAM ajena fija), `capacityMiB` por GPU (presupuesto fijo).

Por modelo:

```yaml
models:
  ornith-1.5-35b-a3b-p40:
    cmd: '${server-p40} --model /models/gguf/ornith-1.5/Ornith-1.5-35B-A3B-IQ4_XS.gguf -c 131072 -ctk q8_0 -ctv q8_0'
    ttl: 600                 # se descarga tras 10 min sin uso
    placement:
      singleMiB: 20480       # obligatorio con placement activo
      # protected: true      # nunca se desaloja
      # policy: {mode: prefer, gpus: [GPU-…]}   # auto | prefer | force | split
      # maxReplicas: 2       # réplica elástica (apagada en producción)
```

Con placement activo **no** se usa `CUDA_VISIBLE_DEVICES` ni `capacities` en los modelos: el router elige la GPU.

## 6. Funciones avanzadas (opcionales)

- **Réplicas elásticas** (`maxReplicas: 2`): si todas las ranuras de un modelo están ocupadas y la otra GPU
  está vacía, carga una segunda copia allí cuando el ahorro estimado supera `replicaMinSavingsSeconds`.
  No desaloja a otros para hacerlo. **Apagadas en producción** hasta la prueba A/B (1×2, 1×4, 2×2 ranuras).
- **Colocación manual**: política por modelo (`auto`, `prefer`, `force`, `split`), mover un modelo de tarjeta
  con vista previa y confirmación, reasignar una petición en cola, y la cabecera
  `X-Llama-Swap-GPU` por petición. Ver [placement-api](../development/placement-api.md).
- **Contexto por petición** (`X-Llama-Swap-Context-Tokens`, hasta `placement.maxContextTokens`).
- **Estado en vivo**: `GET /api/placement` (GPUs con capacidad/uso/efectiva, instancias, peticiones en cola).

## 7. Gestor de modelos (Model Manager)

- Busca en Hugging Face, descarga (reanudable, verifica checksum, nunca registra un fichero a medias),
  registra/edita/borra modelos y limpia restos en disco. NVMe = `/models/gguf`, HDD = `/models-cold/gguf`.
- Al registrar con placement activo escribe `placement.singleMiB` (estimación de VRAM a partir del GGUF).
- Si el repositorio **no tiene GGUF** (solo safetensors) lo dice y sugiere repositorios GGUF del mismo modelo.
- La reserva "Balanced" aplica como mínimo **15 %** aunque se elija menos; la pantalla muestra
  "5% selected → 15% applied".
- No deja borrar un GGUF que esté usando un modelo cargado (aunque el PID no sea visible en el contenedor).
- Cada guardado escribe la config de forma atómica con copia `config.yaml.bak-manager-*` y **recarga**
  llama-swap. La recarga espera a que terminen las peticiones en curso (las nuevas esperan) y no se repite si
  el contenido no cambió. ⚠️ Sigue reiniciando todos los modelos cargados aunque no hayan cambiado.

## 8. Chat de ayuda

Panel de ayuda con herramientas MCP **de solo lectura** (estado, modelos, placement). El contexto de la
página y los resultados de herramientas se tratan como datos, no como instrucciones; no se exponen claves
(manager key, API keys, `Authorization`). Las respuestas del modelo se muestran **saneadas**: el HTML del
modelo se ve como texto (p. ej. `Option<String>`), sin ejecutar scripts ni atributos `on*`.

## 9. Operación

- Comprobaciones tras desplegar: `curl -s localhost:<puerto>/api/placement` → en cada GPU `effectiveBytes ≥ 0`,
  sin aviso "GPU UUID is absent", ranuras correctas por instancia; el log del servicio sin errores.
- Vuelta atrás: guardar binario y config con sello de tiempo antes de cambiar; restaurar con
  `install -m 0755 <copia> <ruta-del-binario>` (un `cp` sobre el binario en uso falla con "Text file busy")
  y reiniciar el servicio.
- Validar una config antes de activarla con el binario nuevo y las mismas variables de entorno que usa el
  servicio (por ejemplo las de `/proc/$MAINPID/environ`).

## 10. Limitaciones conocidas y pendiente

- La config se lee en **modo estricto**: una clave desconocida (o mal escrita) hace que no cargue. Revisa el
  log tras editar a mano.
- La recarga reinicia todos los modelos, aunque solo cambie uno.
- El reparto automático entre GPUs solo funciona con NVIDIA (`nvidia-smi`); ver #21.
- La memoria aprendida y la atribución en contenedores son estimaciones; `singleMiB` debe medirse para
  modelos nuevos.
- Las réplicas elásticas están sin validar en carga real.

Resuelto en el lote 3 (#19): captura de métricas con límite de memoria, recarga que drena peticiones y sin
duplicados, procesos `llama-server` que mueren con llama-swap, secretos ocultos en el log de depuración,
víctima de desalojo no seleccionable durante la parada, `clientIP` solo por `RemoteAddr`.
