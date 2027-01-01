"""Recorded-shape inputs for the page: what the three showback reads return, and what the generated tenant RESTAction returns."""
import time

THIS = time.strftime("%Y-%m", time.gmtime())


def row(day, tenant, blueprint, metric, currency, quantity, cost, month=None):
    return {"period": f"{month or THIS}-{day:02d}T00:00:00Z", "org": "o", "tenant": tenant, "blueprint": blueprint, "metric": metric,
            "currency": currency, "quantity": quantity, "cost": cost,
            "usage": quantity, "usageUnit": "USD" if metric == "llm_cost_usd" else "core-hours", "usageState": "ok"}


DAILY = [
    row(2, "acme", "web-shop", "cpu_hours", "EUR", 24, 3.6),
    row(2, "acme", "_gateway", "llm_cost_usd", "USD", 1.25, 1.25),
    row(3, "globex", "_gateway", "llm_cost_usd", "USD", 0.75, 0.75),
    row(3, "globex", "web-shop", "cpu_hours", "EUR", 12, 1.8),
    row(3, "sandbox-test", "web-shop", "cpu_hours", "EUR", 1, 0),
    row(4, "acme", "web-shop", "otel_cpu_seconds", "", 8400, 0),
    row(5, "acme", "web-shop", "cpu_hours", "EUR", 88310, 12.0),
]
OVERVIEW = [
    {**r, "period": r["period"][:8] + "01T00:00:00Z"} for r in DAILY
] + [row(1, "acme", "web-shop", "cpu_hours", "EUR", 100, 15, month="2026-11")]
PRICES = [{"priceListId": "p", "blueprint": "_gateway", "metric": "llm_cost_usd", "unit": "usd", "unitPrice": 1, "currency": "USD", "validFrom": "2026-01-01T00:00:00Z"}]


def stages(items=None, prices=None, overview=None, month=THIS):
    return {"month": month, "showback": {"items": DAILY if items is None else items},
            "overview": {"items": OVERVIEW if overview is None else overview},
            "prices": {"items": PRICES if prices is None else prices}}


TENANT_DAILY = [row(2, "acme", "_gateway", "llm_cost_usd", "USD", 1.25, 1.25), row(2, "acme", "web-shop", "cpu_hours", "EUR", 24, 3.6),
                row(3, "acme", "_gateway", "llm_cost_usd", "USD", 0.5, 0.5), row(3, "acme", "web-shop", "cpu_hours", "EUR", 88310, 12.1),
                row(4, "acme", "web-shop", "otel_cpu_seconds", "", 8400, 0)]
