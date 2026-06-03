## Stateless Conversation

### Turn 1
#### Request 1

```
{
  "model": "gpt-4o",
  "input": [
    {
      "type": "message",
      "role": "user",
      "content": [
        {
          "type": "input_text",
          "text": "input1"
        },
        {
          "type": "input_image",
          "image_url": "img1"
        }
      ]
    }
  ]
}
```

#### Response 1

```
{
  "id": "resp_stateless_turn_1",
  "object": "response",
  "status": "completed",
  "output": [
    {
      "type": "message",
      "role": "assistant",
      "content": [
        {
          "type": "output_text",
          "text": "output1"
        }
      ]
    }
  ]
}
```

### Turn 2

#### Request 2

```
{
  "model": "gpt-4o",
  "input": [
    {
      "type": "message",
      "role": "user",
      "content": [
        {
          "type": "input_text",
          "text": "input1"
        },
        {
          "type": "input_image",
          "image_url": "img1"
        }
      ]
    },
    {
      "type": "message",
      "role": "assistant",
      "content": [
        {
          "type": "output_text",
          "text": "output1"
        }
      ]
    },
    {
      "type": "message",
      "role": "user",
      "content": [
        {
          "type": "input_text",
          "text": "input2"
        },
        {
          "type": "input_image",
          "image_url": "img2"
        }
      ]
    }
  ]
}

```

#### Response 2

```
{
  "id": "resp_stateless_turn_2",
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

- model
- input (array)
    - type (message)
    - role (user, assistant, system, ...)
    - content (array of objects)
        - type (input_text, input_image, ..., output_text)
        - one of
            - text
            - image_url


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
