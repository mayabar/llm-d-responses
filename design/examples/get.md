## Get Response by ID

### Request

```
GET /v1/responses/resp_statefull_turn_2
```

### Response

```
{
  "id": "resp_statefull_turn_2",
  "object": "response",
  "status": "completed",
  "output": [
    {
      "type": "message",
      "role": "assistant",
      "content": [
        {
          "type": "output_text",
          "text": "output2"
        }
      ]
    }
  ]
}
```

### Request Structure

- method (GET)
- path (/v1/responses/{id})
    - id (response identifier returned by a prior POST)


### Response Structure

- id
- object (response)
- status (completed)
- output (array)
    - type (message)
    - role (assistant)
    - content (array of objects)
        - type (output_text)
        - text