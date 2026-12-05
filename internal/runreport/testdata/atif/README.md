# The ATIF schema

`atif-v1.8.schema.json` is the JSON Schema of the Agent Trajectory Interchange
Format, version 1.8. It was generated from the format's reference models in
the Harbor framework (<https://github.com/laude-institute/harbor>,
`src/harbor/models/trajectories`, licensed under the Apache License 2.0) with
`Trajectory.model_json_schema()` from Pydantic, and is kept unchanged.

The export's tests validate against it. The rules the models check beyond the
schema (step ids in order from one, each result answering a call of its own
step, and the fields of a reply only on replies) are checked by the tests
themselves.

To regenerate it, install Harbor and Pydantic and run:

```bash
python -c 'import json; from harbor.models.trajectories import Trajectory; print(json.dumps(Trajectory.model_json_schema(), indent=2, sort_keys=True))'
```
