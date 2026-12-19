# ADR P07 — autorización del override de contexto GPU

**Estado: PROPUESTA PROVISIONAL — requiere revisión antes de implementar.**
**Fecha:** 2026-12-19

## Contexto

El modo placement permite que `X-Llama-Swap-Context-Tokens` solicite una firma de proceso distinta y, por tanto, un drenaje/recambio del modelo residente. P07 exige que un cliente no pueda modificar el contexto por enviar un header arbitrario; solo una identidad autorizada puede solicitarlo.

El borrador local usa `grant.Root`. La PR #3 de upstream fue fusionada en `main` y elimina ese grant. Añade `operator`, `AllowHeaderFlag` y el middleware `StripUngrantedHeaderFlags`. También da `FullAccess` a los hooks `allow` y `apiKeys`; esa lista incluye `operator`, `Model("**")` y `AllowHeaderFlag("*")`. Por ello, comprobar solo `operator` más una credencial bloquearía la cadena `allow` anónima, pero no distinguiría una API key normal de una identidad operadora. Un header sin `AllowHeaderFlag` se elimina antes de llegar al router.

## Decisión propuesta

Introducir un grant específico `contextOverride`, excluido de `FullAccess`. El middleware de placement acepta el override solo cuando concurren:

1. La identidad tiene credencial autenticada y `contextOverride`.
2. El modelo tiene `placement.maxContextTokens > 0` y el valor pedido es entero positivo y no excede el máximo.
3. La configuración de placement puede planificar ese contexto dentro de sus presupuestos.

El `authFile` permite conceder `contextOverride` únicamente a roles/keys explícitos. Las keys de `apiKeys` y el acceso `allow` no lo reciben implícitamente. Si el middleware de headers exige además `allowHeaderFlag`, se usará una flag específica para este header y el ejemplo de `authFile` la concederá junto a `contextOverride`; no se reutilizará `operator` como sustituto de una autorización por operación.

Un header presente sin autorización debe producir HTTP 403, sin llegar al planificador ni usar silenciosamente el contexto por defecto. Como upstream elimina headers internos no autorizados antes del router, la integración deberá preservar una señal segura de “flag retirada” en el contexto de la petición para este header, o modificar el punto de autorización anterior a esa limpieza. No copiar el valor no autorizado a logs ni a métricas.

## Efectos y límites

- El cambio de contexto permanece por petición y no altera la configuración global del modelo.
- La autorización no reserva VRAM ni evita el preflight de capacidad, el drenaje FIFO o la confirmación de parada.
- El grant específico no debe ampliar otros accesos de ruta/modelo ni incorporarse a `FullAccess` por defecto.
- El usuario debe crear una identidad authFile con el grant; claves legacy de `apiKeys` no habilitan el override automáticamente.

## Alternativas evaluadas

- **Conservar `grant.Root`:** incompatible con la API upstream fusionada y demasiado amplio.
- **Usar solo `operator`:** las keys `apiKeys` reciben `FullAccess`, que ya incluye `operator`; no separa a los clientes API del operador.
- **Exigir solo credencial:** autenticar no equivale a autorizar el cambio de uso de VRAM y recarga.
- **Ignorar un header no autorizado y usar el contexto por defecto:** evita la recarga, pero oculta al cliente que su petición no se cumplió; se propone 403.

## Pruebas necesarias antes de aceptar

- `allow` sin credencial + header de contexto → 403 y sin cambio de proceso.
- API key con `FullAccess` estándar + header → 403 y sin cambio de proceso.
- AuthFile key sin `contextOverride` → 403; header retirado sin filtrar el valor en logs.
- AuthFile key con grant explícito + valor válido → preflight, drenaje y recarga; valor inválido/sobre el máximo → 4xx sin mutación.
- Confirmar que el grant no se filtra a peers, no cambia grupos globales y no habilita otros headers.
- Repetir con la implementación integrada sobre el HEAD upstream actual y correr `make test-all`.

## Pendiente

Esta ADR es propuesta, no una decisión autorizada ni una implementación. P07/T13 sigue sin aceptar hasta que OpenCode implemente el grant/middleware y sus pruebas, y Codex revise el diff contra la API upstream y ejecute las pruebas de forma independiente.
